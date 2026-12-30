//go:build integration

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/encrypt"
	"github.com/qiffang/mnemos/server/internal/llm"
	"github.com/qiffang/mnemos/server/internal/repository"
	"github.com/qiffang/mnemos/server/internal/service"
	"github.com/qiffang/mnemos/server/internal/tenant"
)

// stopAfterFirstPart stops the worker as soon as it records its first part, as a
// deploy in the middle of an import would.
type stopAfterFirstPart struct {
	repository.UploadTaskRepo
	stop func()
}

func (r *stopAfterFirstPart) UpdateProgress(ctx context.Context, taskID string, done int) error {
	err := r.UploadTaskRepo.UpdateProgress(ctx, taskID, done)
	r.stop()
	return err
}

type importFixture struct {
	db      *sql.DB
	tasks   repository.UploadTaskRepo
	tenants repository.TenantRepo
	pool    *tenant.TenantPool
}

// newImportFixture prepares a control-plane database that is also the database of
// tenant-1.
func newImportFixture(t *testing.T, ctx context.Context) *importFixture {
	t.Helper()
	dsn := os.Getenv("MNEMO_CREDENTIAL_TEST_DSN")
	if dsn == "" {
		t.Skip("set MNEMO_CREDENTIAL_TEST_DSN to a disposable TiDB DSN")
	}
	db := disposableDatabase(t, ctx, dsn)
	must(t, tenant.InitTiDBTenantSchema(ctx, db, "", 0, 8, false))
	cfg, err := mysql.ParseDSN(dsn)
	must(t, err)
	host, portText, err := net.SplitHostPort(cfg.Addr)
	must(t, err)
	port, err := strconv.Atoi(portText)
	must(t, err)
	var name string
	must(t, db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&name))
	f := &importFixture{db: db, tasks: repository.NewUploadTaskRepo("tidb", db), tenants: repository.NewTenantRepo("tidb", db), pool: tenant.NewPool(tenant.PoolConfig{ConnectTimeout: 20 * time.Second})}
	t.Cleanup(f.pool.Close)
	must(t, f.tenants.Create(ctx, &domain.Tenant{ID: "tenant-1", Name: "tenant-1", DBHost: host, DBPort: port, DBUser: cfg.User, DBPassword: cfg.Passwd, DBName: name, DBTLS: cfg.TLSConfig != "", Provider: "test", Status: domain.TenantActive}))
	return f
}

func (f *importFixture) worker(repo repository.UploadTaskRepo) *service.UploadWorker {
	return service.NewUploadWorker(repo, f.tenants, f.pool, nil, nil, "", 0, 8, false, service.ModeRaw, slog.Default(), 2, encrypt.NewPlainEncryptor(), nil)
}

// add queues an import of count memories and returns the path of its file.
func (f *importFixture) add(t *testing.T, ctx context.Context, taskID string, count int) string {
	t.Helper()
	type entry struct {
		Content string `json:"content"`
	}
	entries := make([]entry, count)
	for i := range entries {
		entries[i].Content = fmt.Sprint(taskID, " memory ", i)
	}
	data, err := json.Marshal(map[string]any{"memories": entries})
	must(t, err)
	path := filepath.Join(t.TempDir(), taskID+".json")
	must(t, os.WriteFile(path, data, 0o600))
	must(t, f.tasks.Create(ctx, &domain.UploadTask{TaskID: taskID, TenantID: "tenant-1", FileName: "import.json", FilePath: path, FileType: domain.FileTypeMemory, Status: domain.TaskPending}))
	return path
}

// runUntilDone runs a worker until the import has ended.
func (f *importFixture) runUntilDone(t *testing.T, ctx context.Context, taskID string) {
	t.Helper()
	worker := f.worker(f.tasks)
	f.stopWhenEnded(ctx, worker, taskID)
	must(t, worker.Run(ctx))
}

func (f *importFixture) stopWhenEnded(ctx context.Context, worker *service.UploadWorker, taskID string) {
	go func() {
		defer worker.Stop()
		for ctx.Err() == nil {
			if task, err := f.tasks.GetByID(ctx, taskID); err == nil && task.Status != domain.TaskPending && task.Status != domain.TaskProcessing {
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
	}()
}

func (f *importFixture) check(t *testing.T, ctx context.Context, when, taskID string, status domain.TaskStatus, done, memories int) {
	t.Helper()
	task, err := f.tasks.GetByID(ctx, taskID)
	must(t, err)
	var total, different int
	must(t, f.db.QueryRowContext(ctx, "SELECT COUNT(*), COUNT(DISTINCT content) FROM memories").Scan(&total, &different))
	if task.Status != status || task.DoneChunks != done || different != memories || total != memories {
		t.Fatalf("%s: status %s, %d parts done, %d memories (%d different), want %s, %d, %d", when, task.Status, task.DoneChunks, total, different, status, done, memories)
	}
}

func TestImportGoesOnAfterAStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newImportFixture(t, ctx)
	path := f.add(t, ctx, "task-1", 250) // three parts

	repo := &stopAfterFirstPart{UploadTaskRepo: f.tasks}
	first := f.worker(repo)
	repo.stop = first.Stop
	must(t, first.Run(ctx))
	f.check(t, ctx, "after the stop", "task-1", domain.TaskPending, 1, 100)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the file is gone: %v", err)
	}
	f.runUntilDone(t, ctx, "task-1")
	f.check(t, ctx, "after the restart", "task-1", domain.TaskDone, 3, 250)
}

// Imports whose file or database is missing used to stay at the head of the queue
// and keep everybody else waiting.
func TestStuckImportsDoNotHoldUpOthers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newImportFixture(t, ctx)
	for i := range 3 { // more than the two slots of the worker
		must(t, os.Remove(f.add(t, ctx, fmt.Sprint("stuck-", i), 1)))
	}
	exec(t, ctx, f.db, "UPDATE upload_tasks SET created_at = NOW() - INTERVAL 1 HOUR")
	f.add(t, ctx, "good", 10)

	f.runUntilDone(t, ctx, "good")
	f.check(t, ctx, "the new import", "good", domain.TaskDone, 1, 10)
	stuck, err := f.tasks.GetByID(ctx, "stuck-0")
	must(t, err)
	if stuck.Status != domain.TaskPending || stuck.ErrorMsg != "" {
		t.Fatalf("stuck import: status %s with %q, want it to wait", stuck.Status, stuck.ErrorMsg)
	}
}

func TestAbandonedImportIsResetByTheDatabaseClock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	f := newImportFixture(t, ctx)
	f.add(t, ctx, "abandoned", 1)
	f.add(t, ctx, "running", 1)
	exec(t, ctx, f.db, "UPDATE upload_tasks SET status = 'processing', updated_at = NOW() - INTERVAL IF(task_id = 'abandoned', 36, 34) MINUTE")
	count, err := f.tasks.ResetProcessing(ctx, 35*time.Minute)
	must(t, err)
	if count != 1 {
		t.Fatalf("reset %d imports, want 1", count)
	}
	tasks, err := f.tasks.FetchPending(ctx, 5, []string{"abandoned"})
	must(t, err)
	if len(tasks) != 0 {
		t.Fatalf("claimed %d excluded imports", len(tasks))
	}
	tasks, err = f.tasks.FetchPending(ctx, 5, []string{"running"})
	must(t, err)
	if len(tasks) != 1 || tasks[0].TaskID != "abandoned" {
		t.Fatalf("claimed %v, want the abandoned import", tasks)
	}
}

// TiDB does not lock rows with SKIP LOCKED, so only the status change decides who
// owns an import.
func TestOneImportIsClaimedOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	f := newImportFixture(t, ctx)
	const count = 10
	for i := range count {
		f.add(t, ctx, fmt.Sprint("task-", i), 1)
	}
	var mu sync.Mutex
	claims := map[string]int{}
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 4 {
				tasks, err := f.tasks.FetchPending(ctx, 5, nil)
				if err != nil {
					continue // A write conflict claims nothing.
				}
				mu.Lock()
				for _, task := range tasks {
					claims[task.TaskID]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(claims) != count {
		t.Fatalf("claimed %d of %d imports", len(claims), count)
	}
	for id, n := range claims {
		if n != 1 {
			t.Errorf("%s was claimed %d times", id, n)
		}
	}
}

// failProgressOnce loses the answer of the second progress update, after the part
// itself was stored.
type failProgressOnce struct {
	repository.UploadTaskRepo
	calls int
}

func (r *failProgressOnce) UpdateProgress(ctx context.Context, taskID string, done int) error {
	if r.calls++; r.calls == 2 {
		return errors.New("control-plane database went away")
	}
	return r.UploadTaskRepo.UpdateProgress(ctx, taskID, done)
}

func TestStoredPartIsNotImportedTwice(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newImportFixture(t, ctx)
	f.add(t, ctx, "task-1", 250)

	repo := &failProgressOnce{UploadTaskRepo: f.tasks}
	first := f.worker(repo)
	f.stopWhenPending(ctx, first, "task-1")
	must(t, first.Run(ctx))
	f.check(t, ctx, "after the lost answer", "task-1", domain.TaskPending, 1, 200)
	f.checkError(t, ctx, "task-1", "Imported 1 of 3 parts. The next part failed.")

	f.runUntilDone(t, ctx, "task-1")
	f.check(t, ctx, "at the end", "task-1", domain.TaskDone, 3, 250)
	f.checkError(t, ctx, "task-1", "")
}

// stopWhenPending stops worker once the import has started and is pending again.
func (f *importFixture) stopWhenPending(ctx context.Context, worker *service.UploadWorker, taskID string) {
	go func() {
		defer worker.Stop()
		for ctx.Err() == nil {
			if task, err := f.tasks.GetByID(ctx, taskID); err == nil && task.Status == domain.TaskPending && task.ErrorMsg != "" {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
}

func (f *importFixture) checkError(t *testing.T, ctx context.Context, taskID, want string) {
	t.Helper()
	task, err := f.tasks.GetByID(ctx, taskID)
	must(t, err)
	if task.ErrorMsg != want {
		t.Fatalf("the customer sees %q, want %q", task.ErrorMsg, want)
	}
}

func TestSessionImportTellsWhatItCouldNotStore(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newImportFixture(t, ctx)

	var calls atomic.Int32
	var broken atomic.Bool
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if broken.Load() && bytes.Contains(body, []byte("SECOND PART")) {
			http.Error(w, "overloaded", http.StatusInternalServerError)
			return
		}
		type fact struct {
			Text string `json:"text"`
		}
		facts := []fact{{Text: fmt.Sprintf("The user owns boat number %d", calls.Add(1))}}
		content, _ := json.Marshal(map[string]any{"facts": facts, "memory": []any{}})
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": string(content)}}}})
	}))
	defer model.Close()
	client := llm.New(llm.Config{APIKey: "x", BaseURL: model.URL, Model: "x"})
	worker := func() *service.UploadWorker {
		return service.NewUploadWorker(f.tasks, f.tenants, f.pool, nil, client, "", 0, 8, false, service.ModeSmart, slog.Default(), 1, encrypt.NewPlainEncryptor(), nil)
	}

	messages := make([]map[string]string, 100) // two parts
	for i := range messages {
		messages[i] = map[string]string{"role": "user", "content": fmt.Sprint("message ", i)}
	}
	messages[60]["content"] = "SECOND PART"
	data, err := json.Marshal(map[string]any{"session_id": "s", "messages": messages})
	must(t, err)
	path := filepath.Join(t.TempDir(), "session.json")
	must(t, os.WriteFile(path, data, 0o600))
	must(t, f.tasks.Create(ctx, &domain.UploadTask{TaskID: "task-1", TenantID: "tenant-1", FileName: "session.json", FilePath: path, FileType: domain.FileTypeSession, Status: domain.TaskPending}))

	broken.Store(true)
	first := worker()
	f.stopWhenPending(ctx, first, "task-1")
	must(t, first.Run(ctx))
	task, err := f.tasks.GetByID(ctx, "task-1")
	must(t, err)
	if task.Status != domain.TaskPending || task.DoneChunks != 1 {
		t.Fatalf("status %s with %d parts done, want the second part to wait", task.Status, task.DoneChunks)
	}
	f.checkError(t, ctx, "task-1", "Imported 1 of 2 parts. The next part failed.")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the file is gone: %v", err)
	}

	// Another instance recorded the second part and died before it stored anything.
	exec(t, ctx, f.db, "UPDATE upload_tasks SET status = 'processing', done_chunks = 2, error_msg = NULL, updated_at = NOW() - INTERVAL 1 HOUR")

	broken.Store(false)
	second := worker()
	f.stopWhenEnded(ctx, second, "task-1")
	must(t, second.Run(ctx))
	task, err = f.tasks.GetByID(ctx, "task-1")
	must(t, err)
	// The second part is not imported again, but the customer learns that it may be missing.
	if task.Status != domain.TaskDone || task.DoneChunks != 2 || task.ErrorMsg != "Some parts may be incomplete." {
		t.Fatalf("status %s, %d parts, error %q, want an import that names its doubt", task.Status, task.DoneChunks, task.ErrorMsg)
	}
	var memories int
	must(t, f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM memories WHERE state = 'active'").Scan(&memories))
	if memories != 1 {
		t.Fatalf("%d memories, want the one of the first part", memories)
	}
}
