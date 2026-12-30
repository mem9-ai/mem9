package handler

import (
	"bytes"
	"context"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/middleware"
	"github.com/qiffang/mnemos/server/internal/repository"
	"github.com/qiffang/mnemos/server/internal/service"
)

type captureUploadTasks struct {
	repository.UploadTaskRepo
	tasks []*domain.UploadTask
}

func (r *captureUploadTasks) Create(_ context.Context, task *domain.UploadTask) error {
	r.tasks = append(r.tasks, task)
	return nil
}

// Two instances without a shared disk cannot see each other's files, so the same
// uploaded name must never lead to the same path.
func TestCreateTaskStoresTheFileUnderItsTaskID(t *testing.T) {
	repo, dir := &captureUploadTasks{}, t.TempDir()
	srv := NewServer(nil, repo, dir, nil, nil, "", false, service.ModeSmart, "", slog.Default())
	for _, content := range []string{`{"memories":[]}`, `{"memories":[{}]}`} {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		file, err := form.CreateFormFile("file", "same name.json")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = file.Write([]byte(content))
		_ = form.WriteField("file_type", "memory")
		_ = form.WriteField("agent_id", "agent-a")
		_ = form.Close()
		req := httptest.NewRequest(http.MethodPost, "/imports", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &domain.AuthInfo{TenantID: "tenant-a"}))
		rr := httptest.NewRecorder()
		srv.createTask(rr, req)
		if rr.Code != http.StatusAccepted {
			t.Fatalf("status = %d: %s", rr.Code, rr.Body)
		}

		task := repo.tasks[len(repo.tasks)-1]
		if want := filepath.Join(dir, "tenant-a", "agent-a", task.TaskID+".json"); task.FilePath != want {
			t.Fatalf("path = %s, want %s", task.FilePath, want)
		}
		if task.FileName != "same name.json" {
			t.Fatalf("file name = %q, want the uploaded one", task.FileName)
		}
		if got, err := os.ReadFile(task.FilePath); err != nil || string(got) != content {
			t.Fatalf("stored file = %q, %v", got, err)
		}
	}
}
