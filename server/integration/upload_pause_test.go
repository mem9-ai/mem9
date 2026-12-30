//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/encrypt"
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

func TestImportGoesOnAfterAStop(t *testing.T) {
	dsn := os.Getenv("MNEMO_CREDENTIAL_TEST_DSN")
	if dsn == "" {
		t.Skip("set MNEMO_CREDENTIAL_TEST_DSN to a disposable TiDB DSN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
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
	tenants := repository.NewTenantRepo("tidb", db)
	must(t, tenants.Create(ctx, &domain.Tenant{ID: "tenant-1", Name: "tenant-1", DBHost: host, DBPort: port, DBUser: cfg.User, DBPassword: cfg.Passwd, DBName: name, DBTLS: cfg.TLSConfig != "", Provider: "test", Status: domain.TenantActive}))

	type entry struct {
		Content string `json:"content"`
	}
	entries := make([]entry, 250) // three parts
	for i := range entries {
		entries[i].Content = fmt.Sprint("memory ", i)
	}
	data, err := json.Marshal(map[string]any{"memories": entries})
	must(t, err)
	path := filepath.Join(t.TempDir(), "import.json")
	must(t, os.WriteFile(path, data, 0o600))
	tasks := repository.NewUploadTaskRepo("tidb", db)
	must(t, tasks.Create(ctx, &domain.UploadTask{TaskID: "task-1", TenantID: "tenant-1", FileName: "import.json", FilePath: path, FileType: domain.FileTypeMemory, Status: domain.TaskPending}))

	pool := tenant.NewPool(tenant.PoolConfig{ConnectTimeout: 20 * time.Second})
	defer pool.Close()
	newWorker := func(repo repository.UploadTaskRepo) *service.UploadWorker {
		return service.NewUploadWorker(repo, tenants, pool, nil, nil, "", 0, 8, false, service.ModeRaw, slog.Default(), 1, encrypt.NewPlainEncryptor(), nil)
	}
	check := func(when string, status domain.TaskStatus, done, memories int) {
		t.Helper()
		task, err := tasks.GetByID(ctx, "task-1")
		must(t, err)
		var stored int
		must(t, db.QueryRowContext(ctx, "SELECT COUNT(DISTINCT content) FROM memories").Scan(&stored))
		var total int
		must(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM memories").Scan(&total))
		if task.Status != status || task.DoneChunks != done || stored != memories || total != memories {
			t.Fatalf("%s: status %s, %d parts done, %d memories (%d different), want %s, %d, %d", when, task.Status, task.DoneChunks, total, stored, status, done, memories)
		}
	}

	repo := &stopAfterFirstPart{UploadTaskRepo: tasks}
	first := newWorker(repo)
	repo.stop = first.Stop
	must(t, first.Run(ctx))
	check("after the stop", domain.TaskPending, 1, 100)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the file is gone: %v", err)
	}

	second := newWorker(tasks)
	go func() {
		for ctx.Err() == nil {
			if task, err := tasks.GetByID(ctx, "task-1"); err == nil && task.Status != domain.TaskPending && task.Status != domain.TaskProcessing {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		second.Stop()
	}()
	must(t, second.Run(ctx))
	check("after the restart", domain.TaskDone, 3, 250)
}
