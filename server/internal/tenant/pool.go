package tenant

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/qiffang/mnemos/server/internal/logsafe"
	"github.com/qiffang/mnemos/server/internal/metrics"
)

// ErrPoolFull means the pool cannot take another tenant right now: too many opens
// are in flight or too many retired handles still wait for their close. It says
// nothing about the tenant database itself, so callers can try again later.
var ErrPoolFull = errors.New("tenant pool: total limit reached")

// HandleGrace is how long a handle from Get keeps working after the pool has let
// go of it. Work that keeps a handle past its request must finish within it.
const HandleGrace = time.Hour

// maxRetiredPerSlot is how many retired handles there may be, as a multiple of the
// total limit, before a full pool stops making room. They hold no idle
// connections, so they cost memory only.
const maxRetiredPerSlot = 10

var sqlOpen = sql.Open

type TenantPool struct {
	mu             sync.RWMutex
	conns          map[string]*tenantConn
	retired        map[*sql.DB]*tenantConn
	maxIdle        int
	maxOpen        int
	lifetime       time.Duration
	idleTimeout    time.Duration
	totalLimit     int
	backend        string // "tidb", "postgres", or "db9"
	embedAutoModel string
	stopCh         chan struct{}
	connectGroup   singleflight.Group
	opening        int
	connectTimeout time.Duration
	onClose        func(tenantID string, db *sql.DB)
}

// tenantConn is one tenant database handle. The pool hands it out while it is in
// conns. Afterwards it is retired: callers may still hold it between two queries,
// which the pool cannot see, so it stays open for HandleGrace. The pool's mutex
// guards every field except idleMu and db.
type tenantConn struct {
	db       *sql.DB
	dsn      string
	lastUsed time.Time
	tenantID string

	retired bool
	closeAt time.Time
	// broken marks a handle that failed its ping. It is never handed out again.
	broken bool

	// idleMu orders the calls that change how many idle connections db keeps. A call
	// that lowers the number closes connections without the lock of db. If another
	// call raised it meanwhile, db could close connections that it hands out again.
	idleMu sync.Mutex
}

type PoolConfig struct {
	MaxIdle        int
	MaxOpen        int
	Lifetime       time.Duration
	IdleTimeout    time.Duration
	TotalLimit     int
	Backend        string // "tidb" (default), "postgres", or "db9"
	EmbedAutoModel string
	ConnectTimeout time.Duration
}

func NewPool(cfg PoolConfig) *TenantPool {
	if cfg.MaxIdle == 0 {
		cfg.MaxIdle = 5
	}
	if cfg.MaxOpen == 0 {
		cfg.MaxOpen = 10
	}
	if cfg.Lifetime == 0 {
		cfg.Lifetime = 30 * time.Minute
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = 10 * time.Minute
	}
	if cfg.TotalLimit == 0 {
		cfg.TotalLimit = 200
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 3 * time.Second
	}
	backend := cfg.Backend
	if backend == "" {
		backend = "tidb"
	}

	p := &TenantPool{
		conns:          make(map[string]*tenantConn),
		retired:        make(map[*sql.DB]*tenantConn),
		maxIdle:        cfg.MaxIdle,
		maxOpen:        cfg.MaxOpen,
		lifetime:       cfg.Lifetime,
		idleTimeout:    cfg.IdleTimeout,
		totalLimit:     cfg.TotalLimit,
		backend:        backend,
		embedAutoModel: cfg.EmbedAutoModel,
		stopCh:         make(chan struct{}),
		connectTimeout: cfg.ConnectTimeout,
	}

	go p.evictLoop()
	return p
}

// OnClose sets a function that runs after the pool has closed a handle that Get
// returned earlier. Set it before the first Get.
func (p *TenantPool) OnClose(fn func(tenantID string, db *sql.DB)) {
	p.onClose = fn
}

func (p *TenantPool) Get(ctx context.Context, tenantID string, dsn string) (*sql.DB, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	p.mu.RLock()
	conn, ok := p.conns[tenantID]
	p.mu.RUnlock()

	if ok {
		pingStart := time.Now()
		if err := conn.db.PingContext(ctx); err == nil {
			p.mu.Lock()
			if cached, stillOk := p.conns[tenantID]; stillOk {
				cached.lastUsed = time.Now()
				conn = cached
			}
			p.mu.Unlock()
			return conn.db, nil
		} else if ctx.Err() != nil {
			// The caller gave up. That says nothing about the handle, which other
			// requests share.
			return nil, ctx.Err()
		} else {
			slog.ErrorContext(ctx, "tenant pool cached ping failed",
				"tenant_id", logsafe.TenantID(tenantID),
				"duration_ms", time.Since(pingStart).Milliseconds(),
				"err", logsafe.Error(err, tenantID),
			)
			p.removeIfMatch(tenantID, conn)
		}
	}

	// open tenantDB
	resultCh := p.connectGroup.DoChan(tenantID, func() (any, error) {
		openStart := time.Now()
		db, err := p.openTenantDB(tenantID, dsn)
		if err != nil {
			slog.ErrorContext(ctx, "tenant pool open failed",
				"tenant_id", logsafe.TenantID(tenantID),
				"duration_ms", time.Since(openStart).Milliseconds(),
				"err", logsafe.Error(err, tenantID),
			)
		}
		return db, err
	})

	select {
	case res := <-resultCh:
		if res.Err != nil {
			return nil, res.Err
		}
		db, ok := res.Val.(*sql.DB)
		if !ok {
			return nil, fmt.Errorf("tenant pool: unexpected connection type %T", res.Val)
		}
		return db, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *TenantPool) openTenantDB(tenantID string, dsn string) (*sql.DB, error) {
	p.mu.Lock()
	if conn, ok := p.conns[tenantID]; ok {
		conn.lastUsed = time.Now()
		p.mu.Unlock()
		return conn.db, nil
	}
	// A full pool makes room when the open succeeds, so a tenant database that
	// cannot be reached never pushes out one that works.
	// A retired handle that comes back swaps places with one that leaves, so it is
	// welcome even at the bound of retired handles.
	retired := p.newestRetiredLocked(tenantID, dsn)
	if p.opening >= p.totalLimit || (retired == nil && !p.canRetireLocked()) {
		p.mu.Unlock()
		metrics.TenantPoolRejectionsTotal.Inc()
		return nil, fmt.Errorf("%w (%d)", ErrPoolFull, p.totalLimit)
	}
	p.opening++
	p.mu.Unlock()

	if retired != nil {
		if p.revive(retired) {
			return retired.db, nil
		}
		p.mu.Lock()
		p.opening--
		full := !p.canRetireLocked()
		if !full {
			p.opening++
		}
		p.mu.Unlock()
		if full {
			metrics.TenantPoolRejectionsTotal.Inc()
			return nil, fmt.Errorf("%w (%d)", ErrPoolFull, p.totalLimit)
		}
	}

	driver := "mysql"
	if p.backend == "postgres" || p.backend == "db9" {
		driver = "pgx"
	}
	db, err := sqlOpen(driver, dsn)
	if err != nil {
		p.mu.Lock()
		p.opening--
		p.mu.Unlock()
		return nil, err
	}

	db.SetMaxIdleConns(p.maxIdle)
	db.SetMaxOpenConns(p.maxOpen)
	db.SetConnMaxLifetime(p.lifetime)

	openCtx, cancel := context.WithTimeout(context.Background(), p.connectTimeout)
	defer cancel()

	if err := db.PingContext(openCtx); err != nil {
		_ = db.Close()
		p.mu.Lock()
		p.opening--
		p.mu.Unlock()
		return nil, err
	}
	if p.backend == "tidb" {
		schemaCtx, schemaCancel := context.WithTimeout(context.Background(), p.connectTimeout)
		defer schemaCancel()
		if err := CheckEmbeddingSchemaCompatibility(schemaCtx, db, p.embedAutoModel); err != nil {
			_ = db.Close()
			p.mu.Lock()
			p.opening--
			p.mu.Unlock()
			return nil, err
		}
	}

	now := time.Now()
	p.mu.Lock()
	p.opening--
	// Close/Remove/eviction can mutate this slot while the shared open is in flight.
	// Reuse any handle already published before we reacquire the lock.
	if existing := p.conns[tenantID]; existing != nil {
		existing.lastUsed = now
		p.mu.Unlock()
		_ = db.Close()
		return existing.db, nil
	}
	conn := &tenantConn{db: db, dsn: dsn, tenantID: tenantID}
	evicted := p.activateLocked(conn, now)
	p.mu.Unlock()

	p.syncIdleConns(evicted...)
	return db, nil
}

// newestRetiredLocked returns the tenant's retired handle to try again, if any. A
// handle to another DSN does not count: the tenant database may have moved. The
// caller holds p.mu.
func (p *TenantPool) newestRetiredLocked(tenantID, dsn string) *tenantConn {
	var newest *tenantConn
	for _, conn := range p.retired {
		if conn.tenantID == tenantID && conn.dsn == dsn && !conn.broken && (newest == nil || conn.closeAt.After(newest.closeAt)) {
			newest = conn
		}
	}
	return newest
}

// revive puts a retired handle back into the pool. That saves a new open when
// tenants take turns in a full pool. Like an open, it checks the connection first,
// so a tenant database that cannot be reached pushes nobody out. The caller has
// counted the attempt in p.opening; success takes it off again.
func (p *TenantPool) revive(conn *tenantConn) bool {
	if p.maxOpen > 0 && conn.db.Stats().InUse >= p.maxOpen {
		// Its holders use every connection, so a check would only wait behind them.
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), p.connectTimeout)
	defer cancel()
	// Keep the connection of a successful check for the query that follows.
	conn.idleMu.Lock()
	conn.db.SetMaxIdleConns(p.maxIdle)
	conn.idleMu.Unlock()
	err := conn.db.PingContext(ctx)

	p.mu.Lock()
	if err != nil || p.retired[conn.db] == nil {
		// The check failed, or the handle was closed meanwhile.
		conn.broken = true
		p.mu.Unlock()
		p.syncIdleConns(conn)
		return false
	}
	delete(p.retired, conn.db)
	p.opening--
	evicted := p.activateLocked(conn, time.Now())
	p.mu.Unlock()

	p.syncIdleConns(append(evicted, conn)...)
	return true
}

// activateLocked puts conn into the pool and returns the handles it retired to
// make room, least recently used first. The caller holds p.mu and then passes
// them to syncIdleConns without it.
func (p *TenantPool) activateLocked(conn *tenantConn, now time.Time) []*tenantConn {
	var evicted []*tenantConn
	for len(p.conns) >= p.totalLimit && len(p.conns) > 0 {
		var oldest *tenantConn
		for _, candidate := range p.conns {
			if oldest == nil || candidate.lastUsed.Before(oldest.lastUsed) {
				oldest = candidate
			}
		}
		p.retireLocked(oldest, now)
		metrics.TenantPoolEvictionsTotal.WithLabelValues("full").Inc()
		evicted = append(evicted, oldest)
	}
	conn.retired = false
	conn.lastUsed = now
	p.conns[conn.tenantID] = conn
	return evicted
}

// canRetireLocked reports whether every active handle and every open in flight
// could still be retired within the bound.
func (p *TenantPool) canRetireLocked() bool {
	return len(p.conns)+p.opening < p.totalLimit || len(p.retired)+p.opening < maxRetiredPerSlot*p.totalLimit
}

func (p *TenantPool) Close() {
	close(p.stopCh)

	p.mu.Lock()
	conns, retired := p.conns, p.retired
	p.conns, p.retired = make(map[string]*tenantConn), make(map[*sql.DB]*tenantConn)
	p.mu.Unlock()

	for _, conn := range conns {
		_ = conn.db.Close()
	}
	for _, handle := range retired {
		_ = handle.db.Close()
	}
}

// Remove stops handing out the tenant's handle.
func (p *TenantPool) Remove(tenantID string) {
	p.mu.RLock()
	conn := p.conns[tenantID]
	p.mu.RUnlock()
	p.removeIfMatch(tenantID, conn)
}

func (p *TenantPool) removeIfMatch(tenantID string, expected *tenantConn) bool {
	if expected == nil {
		return false
	}

	p.mu.Lock()
	expected.broken = true
	current, ok := p.conns[tenantID]
	if !ok || current != expected {
		p.mu.Unlock()
		return false
	}
	p.retireLocked(expected, time.Now())
	p.mu.Unlock()

	p.syncIdleConns(expected)
	return true
}

// retireLocked takes conn out of the pool and schedules its close. The caller
// holds p.mu and then calls syncIdleConns without it.
func (p *TenantPool) retireLocked(conn *tenantConn, now time.Time) {
	delete(p.conns, conn.tenantID)
	conn.retired = true
	conn.closeAt = now.Add(HandleGrace)
	p.retired[conn.db] = conn
}

// syncIdleConns lets active handles keep idle connections and makes retired ones
// drop them, so waiting for the close costs no database connections. It reads the
// state again under idleMu, because a handle can change sides more than once
// before the first call gets here.
func (p *TenantPool) syncIdleConns(conns ...*tenantConn) {
	for _, conn := range conns {
		conn.idleMu.Lock()
		p.mu.RLock()
		retired := conn.retired
		p.mu.RUnlock()
		if retired {
			conn.db.SetMaxIdleConns(-1)
		} else {
			conn.db.SetMaxIdleConns(p.maxIdle)
		}
		conn.idleMu.Unlock()
	}
}

func (p *TenantPool) Stats() map[string]time.Time {
	p.mu.RLock()
	defer p.mu.RUnlock()

	stats := make(map[string]time.Time, len(p.conns))
	for tenantID, conn := range p.conns {
		stats[tenantID] = conn.lastUsed
	}
	return stats
}

// Backend returns the configured database backend ("tidb", "postgres", or "db9").
func (p *TenantPool) Backend() string {
	return p.backend
}

func (p *TenantPool) evictLoop() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			now := time.Now()
			p.evictIdle(now)
			p.closeRetired(now)
			p.reportHandles()
		case <-p.stopCh:
			return
		}
	}
}

// evictIdle retires handles that no request has asked for within the idle
// timeout. Work that got its handle earlier may still be running.
func (p *TenantPool) evictIdle(now time.Time) {
	cutoff := now.Add(-p.idleTimeout)
	var evicted []*tenantConn

	p.mu.Lock()
	for _, conn := range p.conns {
		if conn.lastUsed.Before(cutoff) {
			p.retireLocked(conn, now)
			metrics.TenantPoolEvictionsTotal.WithLabelValues("idle").Inc()
			evicted = append(evicted, conn)
		}
	}
	p.mu.Unlock()

	p.syncIdleConns(evicted...)
}

func (p *TenantPool) closeRetired(now time.Time) {
	var due []*tenantConn

	p.mu.Lock()
	for db, conn := range p.retired {
		if !now.Before(conn.closeAt) {
			delete(p.retired, db)
			due = append(due, conn)
		}
	}
	p.mu.Unlock()

	for _, conn := range due {
		if inUse := conn.db.Stats().InUse; inUse > 0 {
			slog.Warn("closing a tenant database handle that is still in use", "tenant_id", logsafe.TenantID(conn.tenantID), "in_use", inUse)
		}
		_ = conn.db.Close()
		if p.onClose != nil {
			p.onClose(conn.tenantID, conn.db)
		}
	}
}

func (p *TenantPool) reportHandles() {
	p.mu.RLock()
	active, retired := len(p.conns), len(p.retired)
	p.mu.RUnlock()

	metrics.TenantPoolHandles.WithLabelValues("active").Set(float64(active))
	metrics.TenantPoolHandles.WithLabelValues("retired").Set(float64(retired))
	metrics.TenantPoolLimit.Set(float64(p.totalLimit))
}
