package service

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/embed"
	"github.com/qiffang/mnemos/server/internal/encrypt"
	"github.com/qiffang/mnemos/server/internal/llm"
	"github.com/qiffang/mnemos/server/internal/logsafe"
	"github.com/qiffang/mnemos/server/internal/metrics"
	"github.com/qiffang/mnemos/server/internal/repository"
	"github.com/qiffang/mnemos/server/internal/tenant"
)

const uploadChunkSize = 50
const uploadMemoryBatchSize = 100

// defaultTaskTimeout must stay below tenant.HandleGrace, or the tenant database can
// close underneath a running import.
const defaultTaskTimeout = 30 * time.Minute

// uploadTurn is how long an import runs before it lets others go first. It stays
// below defaultTaskTimeout, so a long import pauses between two parts instead of
// running into the timeout inside one.
const uploadTurn = 15 * time.Minute

// An import in processing without progress for staleUploadTimeout was abandoned by
// an instance that stopped. Every instance looks for such imports.
const (
	staleUploadTimeout  = defaultTaskTimeout + 5*time.Minute
	staleUploadInterval = 5 * time.Minute
)

// SessionFile is the expected JSON format for session file uploads.
type SessionFile struct {
	AgentID     string          `json:"agent_id"`
	AppID       string          `json:"appId"`
	AppIDLegacy string          `json:"app_id"`
	SessionID   string          `json:"session_id"`
	Messages    []IngestMessage `json:"messages"`

	appIDSet       bool
	appIDLegacySet bool
}

// MemoryFile is the expected JSON format for memory file uploads.
type MemoryFile struct {
	AgentID     string            `json:"agent_id"`
	AppID       string            `json:"appId"`
	AppIDLegacy string            `json:"app_id"`
	Memories    []MemoryFileEntry `json:"memories"`

	appIDSet       bool
	appIDLegacySet bool
}

// MemoryFileEntry is a single memory entry in a memory file.
type MemoryFileEntry struct {
	Content     string         `json:"content"`
	AppID       string         `json:"appId,omitempty"`
	AppIDLegacy string         `json:"app_id,omitempty"`
	Source      string         `json:"source,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	MemoryType  string         `json:"memory_type,omitempty"`

	appIDSet       bool
	appIDLegacySet bool
}

type sessionFileJSON SessionFile

func (f *SessionFile) UnmarshalJSON(data []byte) error {
	var parsed sessionFileJSON
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	*f = SessionFile(parsed)
	return decodeUploadAppIDFields(data, &f.AppID, &f.appIDSet, &f.AppIDLegacy, &f.appIDLegacySet)
}

type memoryFileJSON MemoryFile

func (f *MemoryFile) UnmarshalJSON(data []byte) error {
	var parsed memoryFileJSON
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	*f = MemoryFile(parsed)
	return decodeUploadAppIDFields(data, &f.AppID, &f.appIDSet, &f.AppIDLegacy, &f.appIDLegacySet)
}

type memoryFileEntryJSON MemoryFileEntry

func (e *MemoryFileEntry) UnmarshalJSON(data []byte) error {
	var parsed memoryFileEntryJSON
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	*e = MemoryFileEntry(parsed)
	return decodeUploadAppIDFields(data, &e.AppID, &e.appIDSet, &e.AppIDLegacy, &e.appIDLegacySet)
}

// UploadWorker processes queued upload tasks.
type UploadWorker struct {
	tasks        repository.UploadTaskRepo
	tenants      repository.TenantRepo
	pool         *tenant.TenantPool
	embedder     *embed.Embedder
	llmClient    *llm.Client
	autoModel    string
	autoDims     int
	clientDims   int
	ftsEnabled   bool
	mode         IngestMode
	logger       *slog.Logger
	pollInterval time.Duration
	concurrency  int
	encryptor    encrypt.Encryptor
	activity     *ActivityTracker
	ingestOpts   []IngestOption
	stop         chan struct{}
	stopOnce     sync.Once
	retries      uploadRetries
	large        chan struct{} // holds one entry per large file in memory
}

// NewUploadWorker creates a new UploadWorker.
func NewUploadWorker(
	tasks repository.UploadTaskRepo,
	tenants repository.TenantRepo,
	pool *tenant.TenantPool,
	embedder *embed.Embedder,
	llmClient *llm.Client,
	autoModel string,
	autoDims int,
	clientDims int,
	ftsEnabled bool,
	mode IngestMode,
	logger *slog.Logger,
	concurrency int,
	encryptor encrypt.Encryptor,
	activity *ActivityTracker,
	ingestOptions ...IngestOption,
) *UploadWorker {
	if logger == nil {
		logger = slog.Default()
	}
	if concurrency <= 0 {
		concurrency = 5
	}
	return &UploadWorker{
		tasks:        tasks,
		tenants:      tenants,
		pool:         pool,
		embedder:     embedder,
		llmClient:    llmClient,
		autoModel:    autoModel,
		autoDims:     autoDims,
		clientDims:   clientDims,
		ftsEnabled:   ftsEnabled,
		mode:         mode,
		logger:       logger,
		pollInterval: 5 * time.Second,
		concurrency:  concurrency,
		encryptor:    encryptor,
		activity:     activity,
		ingestOpts:   append([]IngestOption(nil), ingestOptions...),
		stop:         make(chan struct{}),
		large:        make(chan struct{}, largeUploadSlots),
	}
}

// Stop makes Run return once the parts that are being imported are done. An import
// with parts left goes back to the queue with its progress and its file.
func (w *UploadWorker) Stop() {
	w.stopOnce.Do(func() { close(w.stop) })
}

func (w *UploadWorker) stopping() bool {
	select {
	case <-w.stop:
		return true
	default:
		return false
	}
}

// Run starts the background worker loop.
func (w *UploadWorker) Run(ctx context.Context) error {
	logger := w.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("upload worker started")
	defer logger.Info("upload worker stopped")

	w.resetStale(ctx, logger)
	staleTicker := time.NewTicker(staleUploadInterval)
	defer staleTicker.Stop()
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	// Each import takes one slot, so a long one does not hold up the others.
	slots := make(chan struct{}, w.concurrency)
	var running sync.WaitGroup
	defer running.Wait()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-w.stop:
			return nil
		case <-staleTicker.C:
			w.resetStale(ctx, logger)
		case <-ticker.C:
			if w.stopping() { // Both were ready.
				return nil
			}
			free := cap(slots) - len(slots)
			if free == 0 {
				continue
			}
			tasks, err := w.claim(ctx, free)
			if err != nil {
				logger.Error("fetch pending upload tasks failed", "err", err)
				continue
			}
			if len(tasks) == 0 {
				continue
			}
			logger.Info("processing upload tasks", "count", len(tasks))
			for _, task := range tasks {
				slots <- struct{}{}
				running.Add(1)
				w.retries.start(task.TaskID)
				go func() {
					defer func() {
						w.retries.finish(task.TaskID)
						<-slots
						running.Done()
					}()
					if err := w.processTask(ctx, task); err != nil {
						logger.Error("task processing error", "task_id", task.TaskID, "err", err)
					}
				}()
			}
		}
	}
}

// claim takes up to limit imports. Imports that failed here before get only the
// slots that others leave free, however many there are.
func (w *UploadWorker) claim(ctx context.Context, limit int) ([]domain.UploadTask, error) {
	waiting, all := w.retries.excluded(time.Now())
	tasks, err := w.tasks.FetchPending(ctx, limit, all)
	if err != nil || len(tasks) == limit || len(all) == len(waiting) {
		return tasks, err
	}
	again, err := w.tasks.FetchPending(ctx, limit-len(tasks), waiting)
	if err != nil && len(tasks) > 0 {
		return tasks, nil // Run what is claimed; the next poll reports the error.
	}
	return append(tasks, again...), err
}

func (w *UploadWorker) resetStale(ctx context.Context, logger *slog.Logger) {
	count, err := w.tasks.ResetProcessing(ctx, staleUploadTimeout)
	if err != nil {
		logger.Error("reset abandoned upload tasks failed", "err", err)
		return
	}
	if count > 0 {
		logger.Info("reset abandoned upload tasks", "count", count)
	}
}

func (w *UploadWorker) processTask(ctx context.Context, task domain.UploadTask) error {
	logger := w.logger
	if logger == nil {
		logger = slog.Default()
	}
	// The last recorded part of an interrupted session import is skipped and may be
	// missing. Every state recorded from here on says so.
	if task.FileType == domain.FileTypeSession && task.DoneChunks > 0 && strings.Contains(task.ErrorMsg, domain.UploadInterruptedNote) {
		logger.Warn("upload was interrupted; its last recorded part may be missing", "task_id", task.TaskID, "part", task.DoneChunks)
		task.ErrorMsg = uploadIncompleteNote
	}

	// Per-task timeout to prevent indefinite blocking.
	// Use parent ctx for terminal status updates so they succeed even after timeout.
	taskCtx, cancel := context.WithTimeout(ctx, defaultTaskTimeout)
	defer cancel()
	turnEnds := time.Now().Add(uploadTurn)

	// Look for the file first: without it there is no reason to open the database.
	data, release, err := readUpload(task.FilePath, task.FileType, w.large, nil)
	switch {
	case errors.Is(err, ErrUploadBusy):
		return w.deferLarge(ctx, task, logger)
	case errors.Is(err, domain.ErrValidation):
		// Decoding it could take all memory. Uploads are checked, but this one is
		// older than the check or comes from an instance without it.
		return w.failWithMessage(ctx, task, "The file has too many JSON values. Split it into smaller files.", err, logger)
	case os.IsNotExist(err):
		// Another instance may have it.
		return w.retryTask(ctx, task, "The uploaded file is no longer available. Upload it again.", err, logger)
	}
	if err != nil {
		return w.retryTask(ctx, task, "The uploaded file could not be read.", err, logger)
	}
	defer release()

	tenantInfo, err := w.tenants.GetByID(taskCtx, task.TenantID)
	if errors.Is(err, domain.ErrNotFound) {
		return w.failWithMessage(ctx, task, "The Space no longer exists.", err, logger)
	}
	if err != nil {
		return w.retryTask(ctx, task, "The Space could not be looked up.", err, logger)
	}

	// Decrypt password before using
	decryptedPassword, err := w.encryptor.Decrypt(taskCtx, tenantInfo.DBPassword)
	if err != nil {
		// Decrypt failure may be due to encryption type change - don't delete file
		// so operator can fix config and retry
		if updateErr := w.tasks.UpdateStatus(ctx, task.TaskID, domain.TaskFailed, "The credentials of the Space database could not be read."); updateErr != nil {
			logger.Error("failed to update upload task status", "task_id", task.TaskID, "err", updateErr)
		}
		logger.Error("upload task failed: decrypt error (file retained for retry)", "task_id", task.TaskID, "err", err)
		return fmt.Errorf("decrypt tenant password: %w", err)
	}
	tenantInfo.DBPassword = decryptedPassword

	db, err := w.pool.Get(taskCtx, tenantInfo.ID, tenantInfo.DSNForBackend(w.pool.Backend()))
	if errors.Is(err, domain.ErrSchemaIncompatible) {
		return w.failWithMessage(ctx, task, "The Space database has an incompatible schema.", err, logger)
	}
	if err != nil {
		return w.retryTask(ctx, task, "The Space database could not be reached.", err, logger)
	}
	if err := w.ensureRuntimeSchema(taskCtx, db); err != nil {
		return w.retryTask(ctx, task, "The Space database is not ready.", err, logger)
	}

	memRepo := repository.NewMemoryRepo(w.pool.Backend(), db, w.autoModel, w.ftsEnabled, logsafe.ClusterIDForTenant(tenantInfo.ClusterID, tenantInfo.ID))
	ingestSvc := NewIngestService(memRepo, w.llmClient, w.embedder, w.autoModel, w.mode, w.ingestOpts...)

	doneChunks := task.DoneChunks
	agentName := task.AgentID
	if agentName == "" {
		agentName = "upload-worker"
	}

	switch task.FileType {
	case domain.FileTypeSession:
		file, err := parseSessionFile(data)
		if err != nil {
			return w.failTask(ctx, task, fmt.Errorf("parse session file: %w", err), logger)
		}
		if file.AgentID == "" {
			file.AgentID = task.AgentID
		}
		rawFileAppID, _ := resolveUploadAppID(file.AppID, file.appIDSet, file.AppIDLegacy, file.appIDLegacySet)
		fileAppID, err := normalizeUploadAppID(rawFileAppID, "appId")
		if err != nil {
			return w.failTask(ctx, task, fmt.Errorf("validate session app_id: %w", err), logger)
		}
		if file.SessionID == "" {
			file.SessionID = task.SessionID
		}

		chunks := chunkMessages(file.Messages, uploadChunkSize)
		// Handle empty file: mark done immediately
		if len(chunks) == 0 {
			if err := w.tasks.UpdateTotalChunks(taskCtx, task.TaskID, 0); err != nil {
				return w.retryTask(ctx, task, "The import could not be started.", err, logger)
			}
			// Empty file: skip to done
			break
		}

		// Set total_chunks after parsing so progress reporting works correctly.
		if err := w.tasks.UpdateTotalChunks(taskCtx, task.TaskID, len(chunks)); err != nil {
			return w.retryTask(ctx, task, "The import could not be started.", err, logger)
		}

		// Record each part before its work. If the process dies in the middle, the
		// part is skipped, because ingesting it again could store facts twice. The
		// import then says that it may be incomplete.
		for i, chunk := range chunks {
			if i < doneChunks {
				continue
			}
			if w.stopping() || time.Now().After(turnEnds) {
				return w.pauseTask(ctx, task, i, len(chunks), logger)
			}
			if err := w.tasks.UpdateProgress(taskCtx, task.TaskID, i+1); err != nil {
				return w.retryPart(ctx, task, i, len(chunks), err, logger)
			}
			result, err := ingestSvc.Ingest(taskCtx, agentName, IngestRequest{
				AgentID:     file.AgentID,
				AppID:       fileAppID,
				SessionID:   file.SessionID,
				Messages:    chunk,
				Mode:        w.mode,
				RawMemoryID: uploadMemoryID(task.TaskID, i),
			})
			switch {
			case errors.Is(err, domain.ErrValidation) || isInvalidDataError(err):
				return w.failWithMessage(ctx, task, fmt.Sprintf("Part %d of %d contains data that cannot be stored.", i+1, len(chunks)), err, logger)
			case err != nil:
				return w.retryPart(ctx, task, i, len(chunks), err, logger)
			case result.NothingApplied():
				return w.retryPart(ctx, task, i, len(chunks), fmt.Errorf("ingest status %s with %d warnings", result.Status, result.Warnings), logger)
			case result.Warnings > 0:
				// Some facts are stored. Trying again could store them twice.
				if err := w.markIncomplete(ctx, &task, i, len(chunks), result.Warnings, logger); err != nil {
					return err
				}
			}
			w.retries.forget(task.TaskID)
			if i == len(chunks)-1 {
				w.recordMemoryStats(taskCtx, task.TenantID, memRepo)
			} else {
				w.recordActivityOnly(task.TenantID)
			}
		}

	case domain.FileTypeMemory:
		file, err := parseMemoryFile(data, task.AgentID)
		if err != nil {
			return w.failTask(ctx, task, fmt.Errorf("parse memory file: %w", err), logger)
		}
		rawFileAppID, _ := resolveUploadAppID(file.AppID, file.appIDSet, file.AppIDLegacy, file.appIDLegacySet)
		fileAppID, err := normalizeUploadAppID(rawFileAppID, "appId")
		if err != nil {
			return w.failTask(ctx, task, fmt.Errorf("validate memory app_id: %w", err), logger)
		}

		// Handle empty file: mark done immediately
		if len(file.Memories) == 0 {
			if err := w.tasks.UpdateTotalChunks(taskCtx, task.TaskID, 0); err != nil {
				return w.retryTask(ctx, task, "The import could not be started.", err, logger)
			}
			// Empty file: skip to done
			break
		}

		// Set total_chunks after parsing so progress reporting works correctly.
		totalBatches := (len(file.Memories) + uploadMemoryBatchSize - 1) / uploadMemoryBatchSize
		if err := w.tasks.UpdateTotalChunks(taskCtx, task.TaskID, totalBatches); err != nil {
			return w.retryTask(ctx, task, "The import could not be started.", err, logger)
		}

		// Record each part after its work. A part is one transaction and its memories
		// have fixed IDs, so a part that is imported again changes nothing.
		batchIdx := 0
		for i := 0; i < len(file.Memories); i += uploadMemoryBatchSize {
			if batchIdx < doneChunks {
				batchIdx++
				continue // Already processed before crash
			}
			if w.stopping() || time.Now().After(turnEnds) {
				return w.pauseTask(ctx, task, batchIdx, totalBatches, logger)
			}
			end := i + uploadMemoryBatchSize
			if end > len(file.Memories) {
				end = len(file.Memories)
			}
			batch := file.Memories[i:end]
			memories := make([]*domain.Memory, 0, len(batch))
			for j, entry := range batch {
				appID := fileAppID
				if entryAppID, ok := resolveUploadAppID(entry.AppID, entry.appIDSet, entry.AppIDLegacy, entry.appIDLegacySet); ok {
					appID, err = normalizeUploadAppID(entryAppID, fmt.Sprintf("memories[%d].appId", i+j))
					if err != nil {
						return w.failTask(ctx, task, fmt.Errorf("validate memory app_id: %w", err), logger)
					}
				}
				metadata, err := marshalImportedMemoryMetadata(entry.Metadata)
				if err != nil {
					return w.failTask(ctx, task, fmt.Errorf("validate memories[%d] metadata: %w", i+j, err), logger)
				}
				memType := domain.TypeInsight
				if entry.MemoryType != "" {
					memType = domain.MemoryType(entry.MemoryType)
				}
				memories = append(memories, &domain.Memory{
					ID:         uploadMemoryID(task.TaskID, i+j),
					Content:    entry.Content,
					Source:     entry.Source,
					Tags:       entry.Tags,
					Metadata:   metadata,
					MemoryType: memType,
					AgentID:    file.AgentID,
					AppID:      appID,
					State:      domain.StateActive,
					Version:    1,
					UpdatedBy:  agentName,
				})
			}
			writeStart := time.Now()
			bulkErr := memRepo.BulkCreate(taskCtx, memories)
			metrics.MemoryWriteDuration.WithLabelValues("bulk_create", metricStatus(bulkErr)).Observe(time.Since(writeStart).Seconds())
			if errors.Is(bulkErr, domain.ErrDuplicateKey) {
				logger.Info("upload part was stored by an earlier attempt", "task_id", task.TaskID, "part", batchIdx+1)
				bulkErr = nil
			}
			if isInvalidDataError(bulkErr) {
				return w.failWithMessage(ctx, task, fmt.Sprintf("Part %d of %d contains data that cannot be stored.", batchIdx+1, totalBatches), bulkErr, logger)
			}
			if bulkErr != nil {
				return w.retryPart(ctx, task, batchIdx, totalBatches, bulkErr, logger)
			}
			if err := w.tasks.UpdateProgress(taskCtx, task.TaskID, batchIdx+1); err != nil {
				return w.retryPart(ctx, task, batchIdx, totalBatches, err, logger)
			}
			w.retries.forget(task.TaskID)
			clusterID := tenantInfo.ClusterID
			if clusterID == "" {
				clusterID = "default"
			}
			metrics.MemoryChangesTotal.WithLabelValues(logsafe.ClusterIDForTenant(clusterID, tenantInfo.ID)).Add(float64(len(memories)))
			if batchIdx == totalBatches-1 {
				w.recordMemoryStats(taskCtx, task.TenantID, memRepo)
			} else {
				w.recordActivityOnly(task.TenantID)
			}
			batchIdx++
		}

	default:
		return w.failTask(ctx, task, fmt.Errorf("unsupported file type %q", task.FileType), logger)
	}
	// Not taskCtx: the end is recorded even after its timeout or a cancellation.
	statusCtx, cancelStatus := uploadStatusContext(ctx)
	defer cancelStatus()
	if err := w.tasks.UpdateStatus(statusCtx, task.TaskID, domain.TaskDone, incompleteNote(task)); err != nil {
		// Task succeeded but finalization failed - do NOT delete file so retry is possible
		logger.Error("task completed but status update failed - file retained for retry", "task_id", task.TaskID, "err", err)
		return fmt.Errorf("update task status done: %w", err)
	}

	w.retries.forget(task.TaskID)
	// Only delete file after successful finalization
	w.cleanupFile(task, logger)
	logger.Info("upload task completed", "task_id", task.TaskID)
	return nil

}

func (w *UploadWorker) recordActivity(tenantID string) {
	if w == nil || w.activity == nil {
		return
	}
	w.activity.RecordMemoryActivity(tenantID, time.Now().UTC())
}

func (w *UploadWorker) ensureRuntimeSchema(ctx context.Context, db *sql.DB) error {
	backend := "tidb"
	if w.pool != nil {
		backend = w.pool.Backend()
	}
	switch backend {
	case "tidb":
		return tenant.EnsureTiDBTenantRuntimeSchema(ctx, db, w.autoModel, w.autoDims, w.clientDims, w.ftsEnabled)
	case "postgres", "db9":
		return tenant.ValidatePostgresMemoryRuntimeSchema(ctx, db, backend)
	default:
		return fmt.Errorf("unsupported backend %q", backend)
	}
}

// pauseTask puts an import back into the queue between two parts, because the
// process stops or other imports should have a turn. Its done parts are recorded
// already, so the next worker goes on after them.
func (w *UploadWorker) pauseTask(ctx context.Context, task domain.UploadTask, done, total int, logger *slog.Logger) error {
	w.retries.yield(task.TaskID, time.Now())
	ctx, cancel := uploadStatusContext(ctx)
	defer cancel()
	if err := w.tasks.UpdateStatus(ctx, task.TaskID, domain.TaskPending, incompleteNote(task)); err != nil {
		return fmt.Errorf("requeue paused import: %w", err)
	}
	logger.Info("upload task paused", "task_id", task.TaskID, "done_chunks", done, "total_chunks", total)
	return nil
}

// deferLarge puts a large import back into the queue because enough of them run
// here. It must not wait in its slot, or large imports could hold up all others.
func (w *UploadWorker) deferLarge(ctx context.Context, task domain.UploadTask, logger *slog.Logger) error {
	w.retries.postpone(task.TaskID, time.Now())
	ctx, cancel := uploadStatusContext(ctx)
	defer cancel()
	if err := w.tasks.UpdateStatus(ctx, task.TaskID, domain.TaskPending, task.ErrorMsg); err != nil {
		return fmt.Errorf("requeue large import: %w", err)
	}
	logger.Info("large upload task waits for others", "task_id", task.TaskID)
	return nil
}

// uploadStatusContext lets an import record its state although its work was
// canceled. A stopping process waits about three seconds for that.
func uploadStatusContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(context.WithoutCancel(ctx), 2500*time.Millisecond)
}

// uploadIncompleteNote stays with an import from its first part that was stored
// only in part or interrupted, through pauses and retries, to its end.
const uploadIncompleteNote = "Some parts may be incomplete."

func incompleteNote(task domain.UploadTask) string {
	if strings.Contains(task.ErrorMsg, uploadIncompleteNote) {
		return uploadIncompleteNote
	}
	return ""
}

// withIncompleteNote adds the note of an incomplete import to message.
func withIncompleteNote(task domain.UploadTask, message string) string {
	return strings.TrimSpace(message + " " + incompleteNote(task))
}

// markIncomplete records at once that a part was stored only in part, so that the
// import cannot end as a plain success.
func (w *UploadWorker) markIncomplete(ctx context.Context, task *domain.UploadTask, part, total, failures int, logger *slog.Logger) error {
	logger.Warn("upload part imported incompletely", "task_id", task.TaskID, "part", part+1, "total_chunks", total, "failures", failures)
	task.ErrorMsg = uploadIncompleteNote
	ctx, cancel := uploadStatusContext(ctx)
	defer cancel()
	if err := w.tasks.UpdateStatus(ctx, task.TaskID, domain.TaskProcessing, task.ErrorMsg); err != nil {
		return fmt.Errorf("record incomplete import: %w", err)
	}
	return nil
}

// retryPart puts an import back into the queue after part failed without storing
// anything, so that the next attempt starts with that part again.
func (w *UploadWorker) retryPart(ctx context.Context, task domain.UploadTask, part, total int, err error, logger *slog.Logger) error {
	statusCtx, cancel := uploadStatusContext(ctx)
	defer cancel()
	// The part may be recorded as done already. Without this it would be skipped.
	if progressErr := w.tasks.UpdateProgress(statusCtx, task.TaskID, part); progressErr != nil {
		// The import stays in processing. Whoever resets it marks it as interrupted.
		logger.Error("upload part failed and its progress could not be taken back; it will be skipped", "task_id", task.TaskID, "part", part+1, "err", progressErr)
		return fmt.Errorf("take back import progress: %w", errors.Join(progressErr, err))
	}
	task.DoneChunks = part
	policy := uploadPartRetry
	if task.FileType == domain.FileTypeSession {
		policy = uploadSessionPartRetry
	}
	return w.retryWithin(statusCtx, task, policy, fmt.Sprintf("Imported %d of %d parts. The next part failed.", part, total), err, logger)
}

// uploadMemoryID gives a memory of an import the same ID in every attempt.
func uploadMemoryID(taskID string, index int) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("mem9/import/"+taskID+"/"+strconv.Itoa(index))).String()
}

// isInvalidDataError reports a database error that the data itself causes, so that
// another attempt cannot help. Everything else may pass.
func isInvalidDataError(err error) bool {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		switch mysqlErr.Number {
		case 1048, 1264, 1292, 1366, 1406, 3140, 8025: // null, range, value, character set, length, JSON, TiDB entry size
			return true
		}
		return false
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return strings.HasPrefix(pgErr.SQLState(), "22") || strings.HasPrefix(pgErr.SQLState(), "23")
	}
	return false
}

// retryTask puts an import back into the queue after a failure that can pass, and
// keeps its file. After the first part has started, call retryPart instead. This
// instance waits before it tries again, so the import does not hold up others.
// message is shown to the customer; err may name internal hosts and goes to the log
// only.
func (w *UploadWorker) retryTask(ctx context.Context, task domain.UploadTask, message string, err error, logger *slog.Logger) error {
	return w.retryWithin(ctx, task, uploadTaskRetry, message, err, logger)
}

func (w *UploadWorker) retryWithin(ctx context.Context, task domain.UploadTask, policy uploadRetryPolicy, message string, err error, logger *slog.Logger) error {
	now := time.Now()
	attempts, since := w.retries.failed(task.TaskID, task.DoneChunks, now, policy)
	limit := uploadRetryLimit
	if errors.Is(err, os.ErrNotExist) {
		limit = uploadMissingLimit
	}
	if policy.attempts > 0 && attempts >= policy.attempts || now.Sub(since) >= limit || attempts >= uploadAgeMinAttempts && now.Sub(task.CreatedAt) >= uploadAgeLimit {
		logger.Error("upload task gave up", "task_id", task.TaskID, "attempts", attempts, "failing_since", since)
		return w.failWithMessage(ctx, task, message, err, logger)
	}
	if errors.Is(err, os.ErrNotExist) {
		message = "" // Not a problem yet: the instance that has the file will import it.
	}
	statusCtx, cancel := uploadStatusContext(ctx)
	defer cancel()
	if updateErr := w.tasks.UpdateStatus(statusCtx, task.TaskID, domain.TaskPending, withIncompleteNote(task, message)); updateErr != nil {
		return fmt.Errorf("requeue import: %w", errors.Join(updateErr, err))
	}
	logger.Warn("upload task waits for another attempt", "task_id", task.TaskID, "attempts", attempts, "err", err)
	return nil
}

func (w *UploadWorker) recordActivityOnly(tenantID string) {
	if w == nil || w.activity == nil {
		return
	}
	w.activity.RecordMemoryActivityOnly(tenantID, time.Now().UTC())
}

func (w *UploadWorker) recordMemoryStats(ctx context.Context, tenantID string, memRepo repository.MemoryRepo) {
	if w == nil || w.activity == nil || memRepo == nil {
		return
	}

	observedAt := time.Now().UTC()
	total, last7d, err := memRepo.CountStats(ctx)
	if err != nil {
		logger := w.logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("upload memory stats skipped: count stats failed", "tenant_id", logsafe.TenantID(tenantID), "err", logsafe.Error(err, tenantID))
		w.recordActivity(tenantID)
		return
	}
	w.activity.RecordMemoryStats(ctx, tenantID, observedAt, total, last7d, observedAt)
}

// failTask marks task as failed and cleans up the file.
// Uses provided ctx (should be parent ctx, not taskCtx) so status update succeeds even after timeout.
func (w *UploadWorker) failTask(ctx context.Context, task domain.UploadTask, err error, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := uploadStatusContext(ctx)
	defer cancel()
	w.retries.forget(task.TaskID)
	// Update status first, then cleanup file - ensures terminal state is durable
	if updateErr := w.tasks.UpdateStatus(ctx, task.TaskID, domain.TaskFailed, err.Error()); updateErr != nil {
		logger.Error("failed to update upload task status", "task_id", task.TaskID, "err", updateErr)
		// Don't cleanup file if we couldn't mark as failed - allows retry
		return err
	}
	// Only delete file after status is durably failed
	w.cleanupFile(task, logger)
	logger.Error("upload task failed", "task_id", task.TaskID, "err", err)
	return err
}

// failWithMessage ends an import with a message for the customer. err may name
// internal hosts and goes to the log only.
func (w *UploadWorker) failWithMessage(ctx context.Context, task domain.UploadTask, message string, err error, logger *slog.Logger) error {
	logger.Error("upload task cannot go on", "task_id", task.TaskID, "err", err)
	return w.failTask(ctx, task, errors.New(withIncompleteNote(task, message)), logger)
}

// cleanupFile removes the upload file after task reaches terminal state.
func (w *UploadWorker) cleanupFile(task domain.UploadTask, logger *slog.Logger) {
	if task.FilePath == "" {
		return
	}
	if err := os.Remove(task.FilePath); err != nil && !os.IsNotExist(err) {
		if logger == nil {
			logger = slog.Default()
		}
		logger.Error("failed to remove upload file", "task_id", task.TaskID, "path", task.FilePath, "err", err)
	}
}

// marshalImportedMemoryMetadata keeps the reserved external provenance envelope exclusive to
// validated message ingest. A generic memory import has no source message against which the
// envelope can be validated, so any occurrence of the reserved key must fail the task.
func marshalImportedMemoryMetadata(metadata map[string]any) (json.RawMessage, error) {
	if err := validateImportedMemoryMetadata(metadata); err != nil {
		return nil, err
	}
	if metadata == nil {
		return nil, nil
	}
	b, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

func validateImportedMemoryMetadata(metadata map[string]any) error {
	if _, present := metadata[externalProvenanceKey]; present {
		return &domain.ValidationError{
			Field:   "metadata.external_provenance",
			Message: "is reserved for validated message ingest",
		}
	}
	return nil
}

// parseMemoryFile parses upload data as a MemoryFile.
// It accepts two formats:
//   - JSON: {"agent_id":"...","memories":[{"content":"..."},...]}
//   - Markdown/plain-text: the entire file becomes a single memory entry.
func parseMemoryFile(data []byte, fallbackAgentID string) (MemoryFile, error) {
	var file MemoryFile
	if err := json.Unmarshal(data, &file); err == nil && len(file.Memories) > 0 {
		// Validate the whole import before the worker starts batching writes. Keeping this
		// check here prevents a reserved envelope in a later batch from leaving a partially
		// imported file behind; the per-entry write-path check remains defense in depth.
		for i, entry := range file.Memories {
			if err := validateImportedMemoryMetadata(entry.Metadata); err != nil {
				return MemoryFile{}, fmt.Errorf("validate memories[%d] metadata: %w", i, err)
			}
		}
		if file.AgentID == "" {
			file.AgentID = fallbackAgentID
		}
		return file, nil
	}

	// Fall back: treat the entire payload as Markdown / plain-text.
	content := strings.TrimSpace(string(data))
	if content == "" {
		return MemoryFile{AgentID: fallbackAgentID}, nil
	}
	return MemoryFile{
		AgentID: fallbackAgentID,
		Memories: []MemoryFileEntry{
			{Content: content},
		},
	}, nil
}

func normalizeUploadAppID(value string, field string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) > 100 {
		return "", &domain.ValidationError{Field: field, Message: "too long (max 100)"}
	}
	return value, nil
}

func decodeUploadAppIDFields(data []byte, appID *string, appIDSet *bool, legacyAppID *string, legacyAppIDSet *bool) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if rawAppID, ok := raw["appId"]; ok {
		value, err := decodeUploadAppIDField(rawAppID)
		if err != nil {
			return err
		}
		*appID = value
		*appIDSet = true
	}
	if rawAppID, ok := raw["app_id"]; ok {
		value, err := decodeUploadAppIDField(rawAppID)
		if err != nil {
			return err
		}
		*legacyAppID = value
		*legacyAppIDSet = true
	}
	return nil
}

func decodeUploadAppIDField(raw json.RawMessage) (string, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}
	return value, nil
}

func resolveUploadAppID(appID string, appIDSet bool, legacyAppID string, legacyAppIDSet bool) (string, bool) {
	if appIDSet {
		return appID, true
	}
	if legacyAppIDSet {
		return legacyAppID, true
	}
	return "", false
}

// parseSessionFile tries to parse data as a JSON SessionFile first.
// If that fails, it tries JSONL format (one JSON object per line).
// Supports both simple {role, content} lines and OpenClaw's nested
// format: {"type":"message","message":{"role":"...","content":[...]}}.
func parseSessionFile(data []byte) (SessionFile, error) {
	var file SessionFile
	if err := json.Unmarshal(data, &file); err == nil && (len(file.Messages) > 0 || file.AgentID != "" || file.SessionID != "" || file.appIDSet || file.appIDLegacySet) {
		// The columns hold 100 characters. Every attempt would fail after its LLM calls.
		if utf8.RuneCountInString(file.SessionID) > 100 || utf8.RuneCountInString(file.AgentID) > 100 {
			return SessionFile{}, errors.New("session_id and agent_id must have at most 100 characters")
		}
		return file, nil
	}

	// Try JSONL: parse each line, skipping non-message lines.
	var messages []IngestMessage
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024) // up to 10MB per line
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		// Try simple {role, content} format first.
		var simple IngestMessage
		if err := json.Unmarshal(line, &simple); err != nil {
			// Skip lines that aren't valid JSON (metadata, etc.)
			continue
		}
		if simple.Role != "" && simple.Content != "" {
			messages = append(messages, simple)
			continue
		}

		// Try OpenClaw format: {"type":"message","message":{"role":"...","content":[...]}}
		msg := parseOpenClawLine(line)
		if msg != nil {
			messages = append(messages, *msg)
		}
	}
	if err := scanner.Err(); err != nil {
		return SessionFile{}, fmt.Errorf("JSONL scan: %w", err)
	}
	if len(messages) == 0 {
		return SessionFile{}, fmt.Errorf("no valid messages found in file")
	}

	return SessionFile{Messages: messages}, nil
}

// parseOpenClawLine extracts an IngestMessage from an OpenClaw JSONL line.
// OpenClaw format: {"type":"message","message":{"role":"user","content":[{"type":"text","text":"..."}]}}
func parseOpenClawLine(line []byte) *IngestMessage {
	var entry struct {
		Type    string `json:"type"`
		Message struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(line, &entry); err != nil {
		return nil
	}
	if entry.Type != "message" || entry.Message.Role == "" {
		return nil
	}
	role := entry.Message.Role

	content := flattenContentBlocks(entry.Message.Content)
	if content == "" {
		return nil
	}
	return &IngestMessage{Role: role, Content: content}
}

// flattenContentBlocks converts a content field to a plain string.
// Handles both string content and array-of-blocks content
// (e.g. [{"type":"text","text":"..."},{"type":"thinking","thinking":"..."}]).
func flattenContentBlocks(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}

	// Try plain string first.
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}

	// Try array of content blocks.
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}

	var sb strings.Builder
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

func chunkMessages(msgs []IngestMessage, size int) [][]IngestMessage {
	if size <= 0 {
		if len(msgs) == 0 {
			return nil
		}
		return [][]IngestMessage{msgs}
	}
	chunks := make([][]IngestMessage, 0, (len(msgs)+size-1)/size)
	for i := 0; i < len(msgs); i += size {
		end := i + size
		if end > len(msgs) {
			end = len(msgs)
		}
		chunks = append(chunks, msgs[i:end])
	}
	return chunks
}
