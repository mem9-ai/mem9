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

// ErrPoolFull means every slot of the pool is taken by another tenant. It says
// nothing about the tenant database itself, so callers can try again later.
var ErrPoolFull = errors.New("tenant pool: total limit reached")

// HandleGrace is how long a handle from Get keeps working after the pool has let
// go of it. Work that keeps a handle past its request must finish within it.
const HandleGrace = time.Hour

var sqlOpen = sql.Open

type TenantPool struct {
	mu             sync.RWMutex
	conns          map[string]*tenantConn
	retired        []retiredHandle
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
}

type tenantConn struct {
	db       *sql.DB
	lastUsed time.Time
	tenantID string
}

// retiredHandle is a handle the pool no longer hands out. Callers may still hold
// it between two queries, which the pool cannot see, so it stays open for
// HandleGrace instead of being closed at once.
type retiredHandle struct {
	db      *sql.DB
	closeAt time.Time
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
	if len(p.conns)+p.opening >= p.totalLimit {
		p.mu.Unlock()
		metrics.TenantPoolRejectionsTotal.Inc()
		return nil, fmt.Errorf("%w (%d)", ErrPoolFull, p.totalLimit)
	}
	p.opening++
	p.mu.Unlock()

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
	p.conns[tenantID] = &tenantConn{
		db:       db,
		lastUsed: now,
		tenantID: tenantID,
	}
	p.mu.Unlock()
	return db, nil
}

func (p *TenantPool) Close() {
	close(p.stopCh)

	p.mu.Lock()
	conns, retired := p.conns, p.retired
	p.conns, p.retired = make(map[string]*tenantConn), nil
	p.mu.Unlock()

	for _, conn := range conns {
		_ = conn.db.Close()
	}
	for _, handle := range retired {
		_ = handle.db.Close()
	}
}

func (p *TenantPool) Remove(tenantID string) {
	p.mu.Lock()
	conn, ok := p.conns[tenantID]
	if ok {
		p.retireLocked(conn)
	}
	p.mu.Unlock()

	if ok {
		dropIdleConns(conn.db)
	}
}

func (p *TenantPool) removeIfMatch(tenantID string, expected *tenantConn) bool {
	if expected == nil {
		return false
	}

	p.mu.Lock()
	current, ok := p.conns[tenantID]
	if !ok || current != expected {
		p.mu.Unlock()
		return false
	}
	p.retireLocked(expected)
	p.mu.Unlock()

	dropIdleConns(expected.db)
	return true
}

// retireLocked takes conn out of the pool and schedules its close. The caller
// holds p.mu and then calls dropIdleConns without it.
func (p *TenantPool) retireLocked(conn *tenantConn) {
	delete(p.conns, conn.tenantID)
	p.retired = append(p.retired, retiredHandle{db: conn.db, closeAt: time.Now().Add(HandleGrace)})
}

// dropIdleConns makes a retired handle keep a connection only while a query uses
// it, so waiting for its close costs no database connections.
func dropIdleConns(db *sql.DB) {
	db.SetMaxIdleConns(-1)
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
	var evicted []*sql.DB

	p.mu.Lock()
	for _, conn := range p.conns {
		if conn.lastUsed.Before(cutoff) {
			p.retireLocked(conn)
			evicted = append(evicted, conn.db)
		}
	}
	p.mu.Unlock()

	for _, db := range evicted {
		dropIdleConns(db)
	}
}

func (p *TenantPool) closeRetired(now time.Time) {
	var due []*sql.DB

	p.mu.Lock()
	kept := p.retired[:0]
	for _, handle := range p.retired {
		if now.Before(handle.closeAt) {
			kept = append(kept, handle)
		} else {
			due = append(due, handle.db)
		}
	}
	clear(p.retired[len(kept):])
	p.retired = kept
	p.mu.Unlock()

	for _, db := range due {
		if inUse := db.Stats().InUse; inUse > 0 {
			slog.Warn("closing a tenant database handle that is still in use", "in_use", inUse)
		}
		_ = db.Close()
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
