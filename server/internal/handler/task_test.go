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
	"strings"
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

// The middleware hands createTask a copy of the request, so net/http cannot remove
// the temporary files of the form.
func TestCreateTaskLeavesNothingBehindWhenItRefusesAFile(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	repo, dir := &captureUploadTasks{}, t.TempDir()
	srv := NewServer(nil, repo, dir, nil, nil, "", false, service.ModeSmart, "", slog.Default())
	upload := func(content string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		file, err := form.CreateFormFile("file", "a.json")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = file.Write([]byte(content))
		_ = form.WriteField("file_type", "memory")
		_ = form.Close()
		req := httptest.NewRequest(http.MethodPost, "/imports", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		rr := httptest.NewRecorder()
		srv.createTask(rr, req.WithContext(middleware.WithAuthContext(req.Context(), &domain.AuthInfo{TenantID: "tenant-a"})))
		return rr
	}

	rr := upload(`{"memories":[` + strings.Repeat("{},", 600_000) + `{}]}`)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "JSON values") || len(repo.tasks) != 0 {
		t.Fatalf("status = %d: %s, %d tasks", rr.Code, rr.Body, len(repo.tasks))
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "tenant-a", "*.json")); len(files) != 0 {
		t.Fatalf("refused file kept: %v", files)
	}

	content := strings.Repeat("a", 3<<20)
	if rr := upload(content); rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body)
	}
	if got, err := os.ReadFile(repo.tasks[0].FilePath); err != nil || string(got) != content {
		t.Fatalf("stored %d bytes, %v", len(got), err)
	}
	if left, _ := os.ReadDir(temp); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func (r *captureUploadTasks) CountLastDay(_ context.Context, _ string, _ domain.FileType) (int, error) {
	return len(r.tasks), nil
}

func TestCreateTaskTellsTheDailyLimit(t *testing.T) {
	repo, dir := &captureUploadTasks{}, t.TempDir()
	srv := NewServer(nil, repo, dir, nil, nil, "", false, service.ModeSmart, "", slog.Default()).
		WithImportLimits(service.UploadDailyLimits{Space: 1})
	for _, want := range []int{http.StatusAccepted, http.StatusTooManyRequests} {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		file, err := form.CreateFormFile("file", "a.json")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = file.Write([]byte(`{"memories":[{"content":"a"}]}`))
		_ = form.WriteField("file_type", "memory")
		_ = form.Close()
		req := httptest.NewRequest(http.MethodPost, "/imports", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		rr := httptest.NewRecorder()
		srv.createTask(rr, req.WithContext(middleware.WithAuthContext(req.Context(), &domain.AuthInfo{TenantID: "tenant-a"})))
		if rr.Code != want {
			t.Fatalf("status = %d: %s, want %d", rr.Code, rr.Body, want)
		}
		if want == http.StatusTooManyRequests && (rr.Header().Get("Retry-After") == "" || !strings.Contains(rr.Body.String(), "limit of 1 imports in 24 hours")) {
			t.Fatalf("headers %v, body %s", rr.Header(), rr.Body)
		}
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "tenant-a", "*.json")); len(files) != 1 {
		t.Fatalf("files = %v, want only the accepted one", files)
	}
}
