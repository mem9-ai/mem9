package tenant

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qiffang/mnemos/server/internal/domain"
)

type testDriver struct{}

func (testDriver) Open(name string) (driver.Conn, error) {
	return nil, errors.New("open not supported")
}

type testConnector struct {
	pingStarted  chan struct{}
	pingRelease  chan struct{}
	pingDelay    time.Duration
	pingErr      error
	connectErr   error
	queryDelay   time.Duration
	schemaRows   []schemaTestRow
	connectCalls atomic.Int32
	queryCalls   atomic.Int32
	// firstClose, if set, holds up the first connection that is closed.
	closeStarted chan struct{}
	firstClose   chan struct{}
	closeBegun   atomic.Bool
}

type schemaTestRow struct {
	table                string
	extra                string
	generationExpression string
}

func (c *testConnector) Connect(context.Context) (driver.Conn, error) {
	if c.connectErr != nil {
		return nil, c.connectErr
	}
	c.connectCalls.Add(1)
	return &testConn{connector: c}, nil
}

func (c *testConnector) Driver() driver.Driver {
	return testDriver{}
}

type testConn struct{ connector *testConnector }

func (c *testConn) Prepare(query string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}

func (c *testConn) Close() error {
	if c.connector.firstClose != nil && c.connector.closeBegun.CompareAndSwap(false, true) {
		close(c.connector.closeStarted)
		<-c.connector.firstClose
	}
	return nil
}

func (c *testConn) Begin() (driver.Tx, error) {
	return nil, errors.New("begin not supported")
}

func (c *testConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "information_schema.COLUMNS") {
		c.connector.queryCalls.Add(1)
		if c.connector.queryDelay > 0 {
			select {
			case <-time.After(c.connector.queryDelay):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &schemaRows{rows: c.connector.schemaRows}, nil
	}
	return nil, errors.New("query not supported")
}

func (c *testConn) Ping(ctx context.Context) error {
	if c.connector.pingStarted != nil {
		select {
		case c.connector.pingStarted <- struct{}{}:
		default:
		}
	}
	if c.connector.pingRelease != nil {
		select {
		case <-c.connector.pingRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if c.connector.pingDelay > 0 {
		select {
		case <-time.After(c.connector.pingDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.connector.pingErr
}

type schemaRows struct {
	rows []schemaTestRow
	idx  int
}

func (*schemaRows) Columns() []string {
	return []string{"TABLE_NAME", "EXTRA", "GENERATION_EXPRESSION"}
}

func (*schemaRows) Close() error { return nil }

func (r *schemaRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	row := r.rows[r.idx]
	r.idx++
	dest[0] = row.table
	dest[1] = row.extra
	dest[2] = row.generationExpression
	return nil
}

type getResult struct {
	db  *sql.DB
	err error
}

func withSQLOpen(t *testing.T, opener func(driverName, dsn string) (*sql.DB, error)) {
	t.Helper()

	prev := sqlOpen
	sqlOpen = opener
	t.Cleanup(func() {
		sqlOpen = prev
	})
}

func cacheTenantConn(pool *TenantPool, tenantID string, db *sql.DB) {
	pool.mu.Lock()
	pool.conns[tenantID] = &tenantConn{
		db:       db,
		dsn:      tenantID,
		lastUsed: time.Now(),
		tenantID: tenantID,
	}
	pool.mu.Unlock()
}

func startGet(pool *TenantPool, tenantID string, dsn string) (<-chan getResult, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	resultCh := make(chan getResult, 1)
	go func() {
		db, err := pool.Get(ctx, tenantID, dsn)
		resultCh <- getResult{db: db, err: err}
	}()
	return resultCh, cancel
}

func TestNewPool_Defaults(t *testing.T) {
	pool := NewPool(PoolConfig{})
	defer pool.Close()

	if pool.maxIdle != 5 {
		t.Fatalf("maxIdle = %d, want %d", pool.maxIdle, 5)
	}
	if pool.maxOpen != 10 {
		t.Fatalf("maxOpen = %d, want %d", pool.maxOpen, 10)
	}
	if pool.lifetime != 30*time.Minute {
		t.Fatalf("lifetime = %v, want %v", pool.lifetime, 30*time.Minute)
	}
	if pool.idleTimeout != 10*time.Minute {
		t.Fatalf("idleTimeout = %v, want %v", pool.idleTimeout, 10*time.Minute)
	}
	if pool.totalLimit != 200 {
		t.Fatalf("totalLimit = %d, want %d", pool.totalLimit, 200)
	}
	if pool.connectTimeout != 3*time.Second {
		t.Fatalf("connectTimeout = %v, want %v", pool.connectTimeout, 3*time.Second)
	}
}

func TestNewPool_CustomConfig(t *testing.T) {
	cfg := PoolConfig{
		MaxIdle:        2,
		MaxOpen:        4,
		Lifetime:       15 * time.Minute,
		IdleTimeout:    5 * time.Minute,
		TotalLimit:     9,
		ConnectTimeout: 2 * time.Second,
	}
	pool := NewPool(cfg)
	defer pool.Close()

	if pool.maxIdle != cfg.MaxIdle {
		t.Fatalf("maxIdle = %d, want %d", pool.maxIdle, cfg.MaxIdle)
	}
	if pool.maxOpen != cfg.MaxOpen {
		t.Fatalf("maxOpen = %d, want %d", pool.maxOpen, cfg.MaxOpen)
	}
	if pool.lifetime != cfg.Lifetime {
		t.Fatalf("lifetime = %v, want %v", pool.lifetime, cfg.Lifetime)
	}
	if pool.idleTimeout != cfg.IdleTimeout {
		t.Fatalf("idleTimeout = %v, want %v", pool.idleTimeout, cfg.IdleTimeout)
	}
	if pool.totalLimit != cfg.TotalLimit {
		t.Fatalf("totalLimit = %d, want %d", pool.totalLimit, cfg.TotalLimit)
	}
	if pool.connectTimeout != cfg.ConnectTimeout {
		t.Fatalf("connectTimeout = %v, want %v", pool.connectTimeout, cfg.ConnectTimeout)
	}
}

func TestPool_Get_OpenError(t *testing.T) {
	pool := NewPool(PoolConfig{})
	defer pool.Close()

	withSQLOpen(t, func(driverName, dsn string) (*sql.DB, error) {
		return nil, errors.New("open failed")
	})

	_, err := pool.Get(context.Background(), "tenant-1", "tenant-1")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "open failed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPool_Remove_NonExistent(t *testing.T) {
	pool := NewPool(PoolConfig{})
	defer pool.Close()

	pool.Remove("missing-tenant")
}

func TestPool_RemoveIfMatch_DoesNotRemoveReplacement(t *testing.T) {
	pool := NewPool(PoolConfig{})
	defer pool.Close()

	staleDB := sql.OpenDB(&testConnector{})
	freshDB := sql.OpenDB(&testConnector{})

	staleConn := &tenantConn{db: staleDB, lastUsed: time.Now(), tenantID: "tenant-1"}
	freshConn := &tenantConn{db: freshDB, lastUsed: time.Now(), tenantID: "tenant-1"}

	pool.mu.Lock()
	pool.conns["tenant-1"] = staleConn
	pool.mu.Unlock()

	if removed := pool.removeIfMatch("tenant-1", staleConn); !removed {
		t.Fatal("expected initial stale connection to be removed")
	}

	pool.mu.Lock()
	pool.conns["tenant-1"] = freshConn
	pool.mu.Unlock()

	if removed := pool.removeIfMatch("tenant-1", staleConn); removed {
		t.Fatal("expected stale retry removal to leave replacement connection intact")
	}

	pool.mu.RLock()
	got := pool.conns["tenant-1"]
	pool.mu.RUnlock()
	if got != freshConn {
		t.Fatal("expected replacement connection to remain cached")
	}
	if err := freshDB.PingContext(context.Background()); err != nil {
		t.Fatalf("replacement DB should still be open: %v", err)
	}
}

func TestPool_Stats_Empty(t *testing.T) {
	pool := NewPool(PoolConfig{})
	defer pool.Close()

	stats := pool.Stats()
	if len(stats) != 0 {
		t.Fatalf("expected empty stats, got %d", len(stats))
	}
}

func TestPool_Close_Idempotent(t *testing.T) {
	pool := NewPool(PoolConfig{})
	pool.Close()

	dsn := "user:pass@tcp(127.0.0.1:1)/db?parseTime=true"
	_, err := pool.Get(context.Background(), "tenant-1", dsn)
	if err == nil {
		t.Fatal("expected error after Close, got nil")
	}
}

func TestPool_FullPoolMakesRoomForAnotherTenant(t *testing.T) {
	pool := NewPool(PoolConfig{TotalLimit: 2})
	defer pool.Close()
	var opens atomic.Int32
	withSQLOpen(t, func(_, dsn string) (*sql.DB, error) {
		opens.Add(1)
		if dsn == "broken" {
			return sql.OpenDB(&testConnector{connectErr: errors.New("unreachable")}), nil
		}
		return sql.OpenDB(&testConnector{}), nil
	})
	get := func(tenantID string) *sql.DB {
		t.Helper()
		db, err := pool.Get(context.Background(), tenantID, tenantID)
		if err != nil {
			t.Fatalf("Get(%s) error = %v", tenantID, err)
		}
		return db
	}
	cached := func(want ...string) {
		t.Helper()
		stats := pool.Stats()
		if len(stats) != len(want) {
			t.Fatalf("cached tenants = %v, want %v", stats, want)
		}
		for _, tenantID := range want {
			if _, ok := stats[tenantID]; !ok {
				t.Fatalf("cached tenants = %v, want %v", stats, want)
			}
		}
	}

	oldest := get("a")
	get("b")
	if _, err := pool.Get(context.Background(), "broken", "broken"); err == nil {
		t.Fatal("expected an error for the unreachable tenant")
	}
	cached("a", "b") // a failed open pushes nobody out

	get("c")
	cached("b", "c")
	if err := oldest.PingContext(context.Background()); err != nil {
		t.Fatalf("the evicted handle no longer works for its holder: %v", err)
	}
	if idle := oldest.Stats().Idle; idle != 0 {
		t.Fatalf("the evicted handle keeps %d idle connections", idle)
	}

	before := opens.Load()
	if again := get("a"); again != oldest || opens.Load() != before {
		t.Fatal("a returning tenant did not get its handle back")
	}
	cached("a", "c")
	if idle := oldest.Stats().Idle; idle != 1 {
		t.Fatalf("the returned handle has %d idle connections, want the one just checked", idle)
	}
}

func TestPool_BrokenHandleIsNotTriedAgain(t *testing.T) {
	pool := NewPool(PoolConfig{TotalLimit: 1})
	defer pool.Close()
	connector := &testConnector{pingErr: errors.New("gone")}
	withSQLOpen(t, func(string, string) (*sql.DB, error) { return nil, errors.New("unreachable") })
	cacheTenantConn(pool, "tenant-1", sql.OpenDB(connector))

	if _, err := pool.Get(context.Background(), "tenant-1", "tenant-1"); err == nil {
		t.Fatal("expected an error")
	}
	before := connector.connectCalls.Load()
	if _, err := pool.Get(context.Background(), "tenant-1", "tenant-1"); err == nil {
		t.Fatal("expected an error")
	}
	if connector.connectCalls.Load() != before {
		t.Fatal("the broken handle was tried again")
	}
}

func TestPool_HandleThatBreaksWhileItIsEvictedIsNotTriedAgain(t *testing.T) {
	pool := NewPool(PoolConfig{})
	defer pool.Close()
	connector := &testConnector{pingStarted: make(chan struct{}, 1), pingRelease: make(chan struct{}), pingErr: errors.New("gone")}
	fresh := sql.OpenDB(&testConnector{})
	withSQLOpen(t, func(string, string) (*sql.DB, error) { return fresh, nil })
	cacheTenantConn(pool, "tenant-1", sql.OpenDB(connector))

	result, cancel := startGet(pool, "tenant-1", "tenant-1")
	defer cancel()
	<-connector.pingStarted
	pool.evictIdle(time.Now().Add(pool.idleTimeout + time.Minute))
	close(connector.pingRelease)
	if got := <-result; got.err != nil || got.db != fresh {
		t.Fatalf("Get() = %p, %v, want a new handle", got.db, got.err)
	}
	if calls := connector.connectCalls.Load(); calls != 1 {
		t.Fatalf("the broken handle was tried %d times, want once", calls)
	}
}

func TestPool_RetiredHandleToAnotherDSNIsNotRevived(t *testing.T) {
	pool := NewPool(PoolConfig{})
	defer pool.Close()
	opened := map[string]*sql.DB{}
	withSQLOpen(t, func(_, dsn string) (*sql.DB, error) {
		opened[dsn] = sql.OpenDB(&testConnector{})
		return opened[dsn], nil
	})

	for _, dsn := range []string{"old-host", "new-host"} {
		got, err := pool.Get(context.Background(), "tenant-1", dsn)
		if err != nil || got != opened[dsn] {
			t.Fatalf("Get(%s) = %p, %v, want a handle to that host", dsn, got, err)
		}
		pool.evictIdle(time.Now().Add(pool.idleTimeout + time.Minute))
	}
}

func TestPool_ReturningTenantDoesNotWaitForABusyRetiredHandle(t *testing.T) {
	pool := NewPool(PoolConfig{MaxOpen: 1, ConnectTimeout: 5 * time.Second})
	defer pool.Close()
	fresh := sql.OpenDB(&testConnector{})
	withSQLOpen(t, func(string, string) (*sql.DB, error) { return fresh, nil })
	old := sql.OpenDB(&testConnector{})
	old.SetMaxOpenConns(1)
	cacheTenantConn(pool, "tenant-1", old)
	busy, err := old.Conn(context.Background())
	if err != nil {
		t.Fatalf("take the only connection: %v", err)
	}
	pool.evictIdle(time.Now().Add(pool.idleTimeout + time.Minute))

	started := time.Now()
	if got, err := pool.Get(context.Background(), "tenant-1", "tenant-1"); err != nil || got != fresh {
		t.Fatalf("Get() = %p, %v, want a new handle", got, err)
	}
	if waited := time.Since(started); waited > time.Second {
		t.Fatalf("Get() waited %v behind the running query", waited)
	}
	if err := busy.PingContext(context.Background()); err != nil {
		t.Fatalf("the running work lost its connection: %v", err)
	}
	_ = busy.Close()
}

func TestPool_StalledRetiredHandleFailsFastAndEvictsNobody(t *testing.T) {
	pool := NewPool(PoolConfig{TotalLimit: 1, ConnectTimeout: 50 * time.Millisecond})
	defer pool.Close()
	stalled := &testConnector{}
	withSQLOpen(t, func(string, string) (*sql.DB, error) { return nil, errors.New("unreachable") })
	cacheTenantConn(pool, "down", sql.OpenDB(stalled))
	pool.evictIdle(time.Now().Add(pool.idleTimeout + time.Minute))
	stalled.pingRelease = make(chan struct{})
	cacheTenantConn(pool, "healthy", sql.OpenDB(&testConnector{}))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pool.Get(ctx, "down", "down"); err == nil {
		t.Fatal("expected an error")
	}
	if ctx.Err() != nil {
		t.Fatal("the lookup waited for the caller's deadline instead of the connect timeout")
	}
	if _, ok := pool.Stats()["healthy"]; !ok {
		t.Fatal("an unreachable tenant pushed out a healthy one")
	}
	if pool.opening != 0 {
		t.Fatalf("opening = %d after a failed attempt", pool.opening)
	}
}

// A tenant can return while its retired handle still closes idle connections. If the
// handle kept connections again before that ends, database/sql would close some of
// those instead and hand them out afterwards, which panics.
func TestPool_ReturningTenantWaitsForTheCloseOfIdleConnections(t *testing.T) {
	ctx := context.Background()
	connector := &testConnector{closeStarted: make(chan struct{}), firstClose: make(chan struct{})}
	withSQLOpen(t, func(string, string) (*sql.DB, error) { return sql.OpenDB(connector), nil })
	pool := NewPool(PoolConfig{TotalLimit: 1})
	defer pool.Close()

	db, err := pool.Get(ctx, "tenant-a", "dsn")
	if err != nil {
		t.Fatal(err)
	}
	var held [4]*sql.Conn
	for i := range held {
		if held[i], err = db.Conn(ctx); err != nil {
			t.Fatal(err)
		}
	}
	_ = held[0].Close()
	_ = held[1].Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		pool.evictIdle(time.Now().Add(pool.idleTimeout + time.Minute))
	}()
	<-connector.closeStarted
	go func() {
		defer wg.Done()
		if again, err := pool.Get(ctx, "tenant-a", "dsn"); err != nil || again != db {
			t.Errorf("Get() = %p, %v, want the retired handle", again, err)
		}
	}()
	time.Sleep(50 * time.Millisecond) // Let the tenant return as far as it can.
	_ = held[2].Close()
	_ = held[3].Close()
	close(connector.firstClose)
	wg.Wait()

	for i := range held {
		if held[i], err = db.Conn(ctx); err != nil {
			t.Fatal(err)
		}
		if err := held[i].Raw(func(conn any) error {
			if conn == nil {
				return errors.New("closed already")
			}
			return nil
		}); err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
	}
	for _, conn := range held {
		_ = conn.Close()
	}
}

func TestPool_RetiredHandlesAreBoundedAndReported(t *testing.T) {
	pool := NewPool(PoolConfig{TotalLimit: 1})
	defer pool.Close()
	withSQLOpen(t, func(string, string) (*sql.DB, error) { return sql.OpenDB(&testConnector{}), nil })
	closed := map[string]int{}
	pool.OnClose(func(tenantID string, _ *sql.DB) { closed[tenantID]++ })

	for i := range maxRetiredPerSlot + 1 {
		if _, err := pool.Get(context.Background(), fmt.Sprint("tenant-", i), "dsn"); err != nil {
			t.Fatalf("tenant %d: %v", i, err)
		}
	}
	if _, err := pool.Get(context.Background(), "one-too-many", "dsn"); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("error = %v, want ErrPoolFull", err)
	}
	last := fmt.Sprint("tenant-", maxRetiredPerSlot)
	for _, returning := range []string{"tenant-0", last} {
		if _, err := pool.Get(context.Background(), returning, "dsn"); err != nil {
			t.Fatalf("%s was refused although it has a handle: %v", returning, err)
		}
	}
	if pool.opening != 0 || len(pool.retired) != maxRetiredPerSlot {
		t.Fatalf("opening = %d, retired = %d", pool.opening, len(pool.retired))
	}

	pool.closeRetired(time.Now().Add(HandleGrace + time.Minute))
	if len(closed) != maxRetiredPerSlot || closed["tenant-0"] != 1 {
		t.Fatalf("closed handles = %v, want one for each of %d tenants", closed, maxRetiredPerSlot)
	}
	if _, err := pool.Get(context.Background(), "one-too-many", "dsn"); err != nil {
		t.Fatalf("the pool did not recover: %v", err)
	}
}

// Run with -race. Many tenants take turns in a small pool while others hold on to
// their handles across queries.
func TestPool_ConcurrentTurnover(t *testing.T) {
	pool := NewPool(PoolConfig{TotalLimit: 4})
	defer pool.Close()
	var owners sync.Map
	withSQLOpen(t, func(_, dsn string) (*sql.DB, error) {
		db := sql.OpenDB(&testConnector{})
		owners.Store(db, dsn)
		return db, nil
	})

	var wg sync.WaitGroup
	for worker := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				tenantID := fmt.Sprint("tenant-", (worker*7+i)%24)
				db, err := pool.Get(context.Background(), tenantID, tenantID)
				if errors.Is(err, ErrPoolFull) {
					continue
				}
				if err != nil {
					t.Errorf("Get() error = %v", err)
					return
				}
				if owner, _ := owners.Load(db); owner != tenantID {
					t.Errorf("%s got the database of %v", tenantID, owner)
					return
				}
				if i%10 == 0 {
					pool.evictIdle(time.Now().Add(pool.idleTimeout + time.Minute))
				}
				if err := db.PingContext(context.Background()); err != nil {
					t.Errorf("held handle failed: %v", err)
					return
				}
				if active := len(pool.Stats()); active > 4 {
					t.Errorf("%d active handles, limit 4", active)
				}
			}
		}()
	}
	wg.Wait()

	pool.mu.RLock()
	defer pool.mu.RUnlock()
	for _, conn := range pool.conns {
		if conn.retired || pool.retired[conn.db] != nil {
			t.Error("a handle is active and retired at once")
		}
	}
}

func TestPool_Get_SameTenantOpenUsesSingleflight(t *testing.T) {
	pool := NewPool(PoolConfig{ConnectTimeout: time.Second})
	defer pool.Close()

	slowConnector := &testConnector{
		pingStarted: make(chan struct{}, 1),
		pingRelease: make(chan struct{}),
	}
	var openCalls atomic.Int32
	withSQLOpen(t, func(driverName, dsn string) (*sql.DB, error) {
		openCalls.Add(1)
		if dsn != "tenant-1" {
			return nil, fmt.Errorf("unexpected dsn %q", dsn)
		}
		return sql.OpenDB(slowConnector), nil
	})

	firstCh, cancelFirst := startGet(pool, "tenant-1", "tenant-1")
	defer cancelFirst()

	select {
	case <-slowConnector.pingStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first ping to start")
	}

	secondCh, cancelSecond := startGet(pool, "tenant-1", "tenant-1")
	defer cancelSecond()

	close(slowConnector.pingRelease)

	first := <-firstCh
	second := <-secondCh
	if first.err != nil {
		t.Fatalf("first Get error: %v", first.err)
	}
	if second.err != nil {
		t.Fatalf("second Get error: %v", second.err)
	}
	if first.db != second.db {
		t.Fatal("expected both callers to receive the same cached *sql.DB")
	}
	if openCalls.Load() != 1 {
		t.Fatalf("sqlOpen calls = %d, want 1", openCalls.Load())
	}
	if slowConnector.connectCalls.Load() != 1 {
		t.Fatalf("connector connects = %d, want 1", slowConnector.connectCalls.Load())
	}
}

func TestPool_Get_CachedPingFailureReopensConnection(t *testing.T) {
	pool := NewPool(PoolConfig{ConnectTimeout: time.Second})
	defer pool.Close()

	staleDB := sql.OpenDB(&testConnector{pingErr: errors.New("ping failed")})
	cacheTenantConn(pool, "tenant-1", staleDB)

	freshConnector := &testConnector{}
	var openCalls atomic.Int32
	withSQLOpen(t, func(driverName, dsn string) (*sql.DB, error) {
		openCalls.Add(1)
		if dsn != "tenant-1" {
			return nil, fmt.Errorf("unexpected dsn %q", dsn)
		}
		return sql.OpenDB(freshConnector), nil
	})

	db, err := pool.Get(context.Background(), "tenant-1", "tenant-1")
	if err != nil {
		t.Fatalf("Get error: %v", err)
	}
	if db == staleDB {
		t.Fatal("expected stale cached DB to be replaced after ping failure")
	}
	if openCalls.Load() != 1 {
		t.Fatalf("sqlOpen calls = %d, want 1", openCalls.Load())
	}
	if freshConnector.connectCalls.Load() != 1 {
		t.Fatalf("connector connects = %d, want 1", freshConnector.connectCalls.Load())
	}
}

func TestPool_Get_SlowOpenDoesNotBlockOtherCachedTenant(t *testing.T) {
	pool := NewPool(PoolConfig{ConnectTimeout: time.Second})
	defer pool.Close()

	slowConnector := &testConnector{
		pingStarted: make(chan struct{}, 1),
		pingRelease: make(chan struct{}),
	}
	fastConnector := &testConnector{}
	cachedDB := sql.OpenDB(fastConnector)
	cacheTenantConn(pool, "tenant-b", cachedDB)

	withSQLOpen(t, func(driverName, dsn string) (*sql.DB, error) {
		if dsn != "tenant-a" {
			return nil, fmt.Errorf("unexpected dsn %q", dsn)
		}
		return sql.OpenDB(slowConnector), nil
	})

	slowCh, cancelSlow := startGet(pool, "tenant-a", "tenant-a")
	defer cancelSlow()

	select {
	case <-slowConnector.pingStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for slow ping to start")
	}

	fastCtx, cancelFast := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelFast()

	db, err := pool.Get(fastCtx, "tenant-b", "tenant-b")
	if err != nil {
		t.Fatalf("cached tenant Get error: %v", err)
	}
	if db != cachedDB {
		t.Fatal("expected cached tenant DB to be returned")
	}

	close(slowConnector.pingRelease)
	if slow := <-slowCh; slow.err != nil {
		t.Fatalf("slow tenant Get error: %v", slow.err)
	}
}

func TestPool_Get_InFlightOpenCountsTowardTotalLimit(t *testing.T) {
	pool := NewPool(PoolConfig{TotalLimit: 1, ConnectTimeout: time.Second})
	defer pool.Close()

	slowConnector := &testConnector{
		pingStarted: make(chan struct{}, 1),
		pingRelease: make(chan struct{}),
	}
	var openCalls atomic.Int32
	withSQLOpen(t, func(driverName, dsn string) (*sql.DB, error) {
		openCalls.Add(1)
		switch dsn {
		case "tenant-a":
			return sql.OpenDB(slowConnector), nil
		case "tenant-b":
			return sql.OpenDB(&testConnector{}), nil
		default:
			return nil, fmt.Errorf("unexpected dsn %q", dsn)
		}
	})

	slowCh, cancelSlow := startGet(pool, "tenant-a", "tenant-a")
	defer cancelSlow()

	select {
	case <-slowConnector.pingStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for slow ping to start")
	}

	_, err := pool.Get(context.Background(), "tenant-b", "tenant-b")
	if err == nil {
		t.Fatal("expected total limit error, got nil")
	}
	if !errors.Is(err, ErrPoolFull) {
		t.Fatalf("unexpected error: %v", err)
	}
	if openCalls.Load() != 1 {
		t.Fatalf("sqlOpen calls = %d, want 1", openCalls.Load())
	}

	close(slowConnector.pingRelease)
	if slow := <-slowCh; slow.err != nil {
		t.Fatalf("slow tenant Get error: %v", slow.err)
	}
}

func TestPool_Get_EmbeddingSchemaMismatchFailsBeforeCaching(t *testing.T) {
	pool := NewPool(PoolConfig{ConnectTimeout: time.Second})
	defer pool.Close()

	connector := &testConnector{
		schemaRows: []schemaTestRow{
			{table: "memories", extra: "STORED GENERATED"},
		},
	}
	withSQLOpen(t, func(driverName, dsn string) (*sql.DB, error) {
		return sql.OpenDB(connector), nil
	})

	_, err := pool.Get(context.Background(), "tenant-1", "tenant-1")
	if err == nil {
		t.Fatal("expected schema compatibility error, got nil")
	}
	if !errors.Is(err, domain.ErrSchemaIncompatible) {
		t.Fatalf("expected ErrSchemaIncompatible, got %v", err)
	}
	if !strings.Contains(err.Error(), "memories.embedding is a generated Auto Embed column") {
		t.Fatalf("unexpected error: %v", err)
	}
	if connector.queryCalls.Load() != 1 {
		t.Fatalf("schema query calls = %d, want 1", connector.queryCalls.Load())
	}
	if got := pool.Stats(); len(got) != 0 {
		t.Fatalf("expected mismatched tenant not to be cached, got %+v", got)
	}
}

func TestPool_Get_EmbeddingSchemaCheckUsesFreshTimeoutAfterPing(t *testing.T) {
	pool := NewPool(PoolConfig{ConnectTimeout: 200 * time.Millisecond})
	defer pool.Close()

	connector := &testConnector{
		pingDelay:  150 * time.Millisecond,
		queryDelay: 100 * time.Millisecond,
		schemaRows: []schemaTestRow{
			{table: "memories"},
		},
	}
	withSQLOpen(t, func(driverName, dsn string) (*sql.DB, error) {
		return sql.OpenDB(connector), nil
	})

	db, err := pool.Get(context.Background(), "tenant-1", "tenant-1")
	if err != nil {
		t.Fatalf("Get error: %v", err)
	}
	if db == nil {
		t.Fatal("expected opened DB")
	}
	if connector.queryCalls.Load() != 1 {
		t.Fatalf("schema query calls = %d, want 1", connector.queryCalls.Load())
	}
}

func TestPool_Get_EmbeddingSchemaCheckRunsOnlyOnFirstOpen(t *testing.T) {
	pool := NewPool(PoolConfig{ConnectTimeout: time.Second})
	defer pool.Close()

	connector := &testConnector{
		schemaRows: []schemaTestRow{
			{table: "memories"},
		},
	}
	withSQLOpen(t, func(driverName, dsn string) (*sql.DB, error) {
		return sql.OpenDB(connector), nil
	})

	first, err := pool.Get(context.Background(), "tenant-1", "tenant-1")
	if err != nil {
		t.Fatalf("first Get error: %v", err)
	}
	second, err := pool.Get(context.Background(), "tenant-1", "tenant-1")
	if err != nil {
		t.Fatalf("second Get error: %v", err)
	}
	if first != second {
		t.Fatal("expected cached DB on second Get")
	}
	if connector.queryCalls.Load() != 1 {
		t.Fatalf("schema query calls = %d, want 1", connector.queryCalls.Load())
	}
}

func TestPool_Get_CanceledCallerLeavesSharedHandleOpen(t *testing.T) {
	pool := NewPool(PoolConfig{})
	defer pool.Close()

	connector := &testConnector{pingStarted: make(chan struct{}, 1), pingRelease: make(chan struct{})}
	db := sql.OpenDB(connector)
	cacheTenantConn(pool, "tenant-1", db)

	result, cancel := startGet(pool, "tenant-1", "tenant-1")
	<-connector.pingStarted
	cancel()
	if got := <-result; !errors.Is(got.err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", got.err)
	}

	close(connector.pingRelease)
	if err := db.PingContext(context.Background()); err != nil {
		t.Fatalf("another holder can no longer use the handle: %v", err)
	}
	if got, err := pool.Get(context.Background(), "tenant-1", "tenant-1"); err != nil || got != db {
		t.Fatalf("Get() = %p, %v, want the same cached handle", got, err)
	}
}

func TestPool_LetGoHandleWorksUntilTheGraceEnds(t *testing.T) {
	for name, letGo := range map[string]func(*TenantPool){
		"idle":    func(p *TenantPool) { p.evictIdle(time.Now().Add(p.idleTimeout + time.Minute)) },
		"removed": func(p *TenantPool) { p.Remove("tenant-1") },
		"replaced": func(p *TenantPool) {
			p.removeIfMatch("tenant-1", p.conns["tenant-1"])
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool := NewPool(PoolConfig{TotalLimit: 1})
			defer pool.Close()
			cacheTenantConn(pool, "tenant-1", sql.OpenDB(&testConnector{}))
			// A long import looks its handle up once and pauses between queries.
			held, err := pool.Get(context.Background(), "tenant-1", "tenant-1")
			if err != nil {
				t.Fatalf("Get() error = %v", err)
			}

			letGo(pool)
			if len(pool.Stats()) != 0 {
				t.Fatal("the pool still hands the handle out")
			}
			pool.closeRetired(time.Now().Add(HandleGrace - time.Minute))
			if err := held.PingContext(context.Background()); err != nil {
				t.Fatalf("handle closed under running work: %v", err)
			}
			if idle := held.Stats().Idle; idle != 0 {
				t.Fatalf("a retired handle keeps %d idle connections", idle)
			}

			pool.closeRetired(time.Now().Add(2 * HandleGrace))
			if err := held.PingContext(context.Background()); err == nil {
				t.Fatal("the handle was never closed")
			}
			if len(pool.retired) != 0 {
				t.Fatalf("%d handles are still retired", len(pool.retired))
			}
		})
	}
}

func TestPool_CloseClosesRetiredHandles(t *testing.T) {
	pool := NewPool(PoolConfig{})
	db := sql.OpenDB(&testConnector{})
	cacheTenantConn(pool, "tenant-1", db)
	pool.Remove("tenant-1")
	pool.Close()
	if err := db.PingContext(context.Background()); err == nil {
		t.Fatal("a retired handle outlived the pool")
	}
}
