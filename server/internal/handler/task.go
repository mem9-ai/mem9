package handler

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/logsafe"
	"github.com/qiffang/mnemos/server/internal/service"
)

// Maximum file size for uploads (50MB)
const maxUploadSize = 50 << 20

// uploadFormMemory is how much of an upload is kept in memory. The rest goes to the
// directory for temporary files.
const uploadFormMemory = 1 << 20

// Maximum agent_id length (matches VARCHAR(100) in schema)
const maxAgentIDLength = 100

// --- Response types ---

type taskResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type taskDetail struct {
	ID     string `json:"id"`
	File   string `json:"file"`
	Status string `json:"status"`
	Total  int    `json:"total"`
	Done   int    `json:"done"`
	Error  string `json:"error,omitempty"`
}

type taskListResponse struct {
	Status string       `json:"status"`
	Tasks  []taskDetail `json:"tasks"`
}

// --- Handlers ---

// createTask accepts a file upload and enqueues it for async ingest.
// POST /v1alpha1/mem9s/{tenantID}/imports
func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	// Limit request body size BEFORE ParseMultipartForm to prevent large temp file creation.
	// This closes the body after maxUploadSize bytes, causing ParseMultipartForm to fail early.
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadSize)

	// The middleware copies the request, so net/http does not see the form and does not
	// remove its temporary files.
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	if err := r.ParseMultipartForm(uploadFormMemory); err != nil {
		s.handleError(r.Context(), w, &domain.ValidationError{Message: "invalid multipart form or file too large: " + err.Error()})
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		s.handleError(r.Context(), w, &domain.ValidationError{Field: "file", Message: "file required"})
		return
	}
	defer file.Close()

	auth := authInfo(r)
	if auth.IsChain() {
		var err error
		auth, err = s.firstChainNodeAuth(auth)
		if err != nil {
			s.handleError(r.Context(), w, err)
			return
		}
	}

	agentID := r.FormValue("agent_id")
	if agentID == "" {
		agentID = auth.AgentName
	}
	if agentID != "" {
		// Reject path traversal characters to prevent arbitrary file write/delete.
		if strings.ContainsAny(agentID, "/\\") || strings.Contains(agentID, "..") {
			s.handleError(r.Context(), w, &domain.ValidationError{Field: "agent_id", Message: "invalid characters in agent_id"})
			return
		}
		if len(agentID) > maxAgentIDLength {
			agentID = ""
		}
	}
	sessionID := r.FormValue("session_id")
	fileType := r.FormValue("file_type")
	if fileType != string(domain.FileTypeSession) && fileType != string(domain.FileTypeMemory) {
		s.handleError(r.Context(), w, &domain.ValidationError{Field: "file_type", Message: "must be session or memory"})
		return
	}

	taskID := uuid.New().String()

	// Directory: {uploadDir}/{tenantID}/{agentID}/
	dir := filepath.Join(s.uploadDir, auth.TenantID, agentID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.handleError(r.Context(), w, err)
		return
	}

	fileName, err := sanitizeFilename(filepath.Base(header.Filename))
	if err != nil {
		s.handleError(r.Context(), w, &domain.ValidationError{Field: "file", Message: err.Error()})
		return
	}

	// The task ID makes the path unique across instances. With the uploaded name in
	// the path, two instances could hold different files at the same path, and one
	// would import the wrong content.
	filePath := filepath.Join(dir, taskID+".json")
	dst, err := os.OpenFile(filePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		s.handleError(r.Context(), w, err)
		return
	}

	// Enforce file size limit during copy
	limitedReader := io.LimitReader(file, maxUploadSize+1)
	written, err := io.Copy(dst, limitedReader)
	if err != nil {
		dst.Close()
		if removeErr := os.Remove(filePath); removeErr != nil {
			s.logger.Error("failed to remove file after copy failure", "path", filePath, "err", removeErr)
		}
		s.handleError(r.Context(), w, err)
		return
	}
	if written > maxUploadSize {
		dst.Close()
		if removeErr := os.Remove(filePath); removeErr != nil {
			s.logger.Error("failed to remove oversized file", "path", filePath, "err", removeErr)
		}
		s.handleError(r.Context(), w, &domain.ValidationError{Field: "file", Message: fmt.Sprintf("file exceeds maximum size of %d bytes", maxUploadSize)})
		return
	}
	if err := dst.Close(); err != nil {
		if removeErr := os.Remove(filePath); removeErr != nil {
			s.logger.Error("failed to remove file after close failure", "path", filePath, "err", removeErr)
		}
		s.handleError(r.Context(), w, err)
		return
	}

	if err := s.uploadChecker.Check(r.Context(), filePath, domain.FileType(fileType)); err != nil {
		if removeErr := os.Remove(filePath); removeErr != nil {
			s.logger.Error("failed to remove refused upload file", "path", filePath, "err", removeErr)
		}
		if errors.Is(err, service.ErrUploadBusy) {
			w.Header().Set("Retry-After", "30")
			respondError(w, http.StatusServiceUnavailable, "Too many large files are being uploaded. Try again in a minute.")
			return
		}
		s.handleError(r.Context(), w, err)
		return
	}

	task := &domain.UploadTask{
		TaskID:    taskID,
		TenantID:  auth.TenantID,
		FileName:  fileName,
		FilePath:  filePath,
		AgentID:   agentID,
		SessionID: sessionID,
		FileType:  domain.FileType(fileType),
		Status:    domain.TaskPending,
	}
	if err := s.uploadChecker.Create(r.Context(), task); err != nil {
		if removeErr := os.Remove(filePath); removeErr != nil {
			s.logger.Error("leaked upload file after task create failure", "path", filePath, "err", removeErr)
		}
		var limitErr *service.UploadDailyLimitError
		if errors.As(err, &limitErr) {
			s.logger.Warn("import refused by a daily limit", "tenant_id", logsafe.TenantID(auth.TenantID), "file_type", fileType, "reason", err.Error())
			w.Header().Set("Retry-After", "3600")
			respondError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		s.handleError(r.Context(), w, err)
		return
	}

	respond(w, http.StatusAccepted, taskResponse{ID: taskID, Status: string(domain.TaskPending)})
}

// listTasks returns all tasks for a tenant with an aggregate status.
// GET /v1alpha1/mem9s/{tenantID}/imports
func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	auth := authInfo(r)
	if auth.IsChain() {
		var err error
		auth, err = s.firstChainNodeAuth(auth)
		if err != nil {
			s.handleError(r.Context(), w, err)
			return
		}
	}
	tasks, err := s.uploadTasks.ListByTenant(r.Context(), auth.TenantID)
	if err != nil {
		s.handleError(r.Context(), w, err)
		return
	}

	details := make([]taskDetail, 0, len(tasks))
	done, failed := 0, 0
	for _, t := range tasks {
		switch t.Status {
		case domain.TaskDone:
			done++
		case domain.TaskFailed:
			failed++
		}
		details = append(details, taskDetail{
			ID:     t.TaskID,
			File:   t.FileName,
			Status: string(t.Status),
			Total:  t.TotalChunks,
			Done:   t.DoneChunks,
			Error:  t.ErrorMsg,
		})
	}

	status := "empty"
	if len(tasks) > 0 {
		status = "done"
		if failed > 0 {
			status = "partial"
		} else if done < len(tasks) {
			status = "processing"
		}
	}

	respond(w, http.StatusOK, taskListResponse{Status: status, Tasks: details})
}

// getTask returns a single task by ID.
// GET /v1alpha1/mem9s/{tenantID}/imports/{id}
func (s *Server) getTask(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		s.handleError(r.Context(), w, &domain.ValidationError{Field: "id", Message: "task id required"})
		return
	}

	task, err := s.uploadTasks.GetByID(r.Context(), id)
	if err != nil {
		s.handleError(r.Context(), w, err)
		return
	}

	// Verify tenant ownership.
	auth := authInfo(r)
	if auth.IsChain() {
		var err error
		auth, err = s.firstChainNodeAuth(auth)
		if err != nil {
			s.handleError(r.Context(), w, err)
			return
		}
	}
	if task.TenantID != auth.TenantID {
		s.handleError(r.Context(), w, domain.ErrNotFound)
		return
	}

	respond(w, http.StatusOK, taskDetail{
		ID:     task.TaskID,
		File:   task.FileName,
		Status: string(task.Status),
		Total:  task.TotalChunks,
		Done:   task.DoneChunks,
		Error:  task.ErrorMsg,
	})
}

func sanitizeFilename(name string) (string, error) {
	name = strings.ReplaceAll(name, "\x00", "")
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("invalid filename")
	}
	if strings.ContainsAny(name, "/\\") {
		return "", fmt.Errorf("invalid filename")
	}
	return name, nil
}
