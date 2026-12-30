//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/service"
)

func TestDailyImportLimits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	f := newImportFixture(t, ctx)
	for i, row := range []struct {
		tenantID string
		fileType domain.FileType
		status   domain.TaskStatus
		hours    int
	}{
		{"tenant-1", domain.FileTypeMemory, domain.TaskDone, 1},
		{"tenant-1", domain.FileTypeSession, domain.TaskFailed, 23},
		{"tenant-1", domain.FileTypeSession, domain.TaskDone, 25},
		{"tenant-2", domain.FileTypeSession, domain.TaskProcessing, 0},
	} {
		id := fmt.Sprint("old-", i)
		must(t, f.tasks.Create(ctx, &domain.UploadTask{TaskID: id, TenantID: row.tenantID, FileType: row.fileType, Status: row.status}))
		_, err := f.db.ExecContext(ctx, "UPDATE upload_tasks SET created_at = NOW() - INTERVAL ? HOUR WHERE task_id = ?", row.hours, id)
		must(t, err)
	}
	// The window is the database's, whatever the time zone of its sessions.
	for _, tt := range []struct {
		tenantID string
		fileType domain.FileType
		want     int
	}{{"tenant-1", "", 2}, {"tenant-1", domain.FileTypeSession, 1}, {"", domain.FileTypeSession, 2}, {"", "", 3}, {"tenant-3", "", 0}} {
		if got, err := f.tasks.CountLastDay(ctx, tt.tenantID, tt.fileType); err != nil || got != tt.want {
			t.Fatalf("CountLastDay(%q, %q) = %d, %v, want %d", tt.tenantID, tt.fileType, got, err, tt.want)
		}
	}

	checker := service.NewUploadChecker(f.tasks, true)
	checker.SetDailyLimits(service.UploadDailyLimits{Space: 5, Sessions: 100})
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() {
			errs[i] = checker.Create(ctx, &domain.UploadTask{TaskID: fmt.Sprint("new-", i), TenantID: "tenant-1", FileType: domain.FileTypeMemory, Status: domain.TaskPending})
		})
	}
	wg.Wait()
	created := 0
	for _, err := range errs {
		var limitErr *service.UploadDailyLimitError
		if err == nil {
			created++
		} else if !errors.As(err, &limitErr) {
			t.Fatal(err)
		}
	}
	if count, err := f.tasks.CountLastDay(ctx, "tenant-1", ""); err != nil || created != 3 || count != 5 {
		t.Fatalf("created %d, now %d in total, %v, want 3 more up to the limit of 5", created, count, err)
	}
}
