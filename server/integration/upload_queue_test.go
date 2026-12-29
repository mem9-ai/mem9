//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/repository"
)

// A task that goes back to the queue must not keep newer tasks waiting.
func TestRequeuedUploadGoesToTheBackOfTheQueue(t *testing.T) {
	dsn := os.Getenv("MNEMO_CREDENTIAL_TEST_DSN")
	if dsn == "" {
		t.Skip("set MNEMO_CREDENTIAL_TEST_DSN to a disposable TiDB DSN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db := disposableDatabase(t, ctx, dsn)
	repo := repository.NewUploadTaskRepo("tidb", db)
	for i := range 3 {
		exec(t, ctx, db, "INSERT INTO upload_tasks(task_id,tenant_id,file_name,file_path,file_type,created_at,updated_at) VALUES(?,'tenant','f','/f','memory',?,?)",
			fmt.Sprint("task-", i), time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC), time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC))
	}

	for _, want := range []string{"task-0", "task-1", "task-2", "task-0"} {
		tasks, err := repo.FetchPending(ctx, 1)
		must(t, err)
		if len(tasks) != 1 || tasks[0].TaskID != want {
			t.Fatalf("fetched %v, want %s", tasks, want)
		}
		must(t, repo.UpdateStatus(ctx, want, domain.TaskPending, ""))
		time.Sleep(1100 * time.Millisecond) // updated_at has whole seconds
	}
}
