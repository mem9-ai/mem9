package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/encrypt"
	"github.com/qiffang/mnemos/server/internal/tenant"
)

func TestChunkMessages(t *testing.T) {
	tests := []struct {
		name     string
		msgs     []IngestMessage
		size     int
		wantLen  int
		wantLast int // length of last chunk
	}{
		{
			name:    "empty",
			msgs:    nil,
			size:    50,
			wantLen: 0,
		},
		{
			name:     "single chunk",
			msgs:     makeMessages(10),
			size:     50,
			wantLen:  1,
			wantLast: 10,
		},
		{
			name:     "exact fit",
			msgs:     makeMessages(100),
			size:     50,
			wantLen:  2,
			wantLast: 50,
		},
		{
			name:     "with remainder",
			msgs:     makeMessages(120),
			size:     50,
			wantLen:  3,
			wantLast: 20,
		},
		{
			name:     "size 1",
			msgs:     makeMessages(3),
			size:     1,
			wantLen:  3,
			wantLast: 1,
		},
		{
			name:     "size 0 falls back to single chunk",
			msgs:     makeMessages(5),
			size:     0,
			wantLen:  1,
			wantLast: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chunks := chunkMessages(tt.msgs, tt.size)
			if len(chunks) != tt.wantLen {
				t.Errorf("got %d chunks, want %d", len(chunks), tt.wantLen)
			}
			if tt.wantLen > 0 && len(chunks[len(chunks)-1]) != tt.wantLast {
				t.Errorf("last chunk has %d msgs, want %d", len(chunks[len(chunks)-1]), tt.wantLast)
			}
			// Verify total count matches.
			total := 0
			for _, c := range chunks {
				total += len(c)
			}
			if total != len(tt.msgs) {
				t.Errorf("total messages in chunks = %d, want %d", total, len(tt.msgs))
			}
		})
	}
}

func TestMarshalImportedMemoryMetadata(t *testing.T) {
	t.Run("nil metadata", func(t *testing.T) {
		raw, err := marshalImportedMemoryMetadata(nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if raw != nil {
			t.Errorf("expected nil, got %s", string(raw))
		}
	})

	t.Run("non-nil metadata", func(t *testing.T) {
		m := map[string]any{"key": "value", "num": 42.0}
		raw, err := marshalImportedMemoryMetadata(m)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if raw == nil {
			t.Fatal("expected non-nil")
		}
		// Verify it round-trips.
		s := string(raw)
		if s == "" || s == "{}" {
			t.Errorf("unexpected empty result: %s", s)
		}
	})

	for _, tt := range []struct {
		name     string
		reserved any
	}{
		{
			name: "valid reserved envelope",
			reserved: map[string]any{
				"schema":            ExternalProvenanceSchema,
				"source_message_id": "message_imported",
			},
		},
		{name: "malformed reserved envelope", reserved: "untrusted"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := marshalImportedMemoryMetadata(map[string]any{
				"external_provenance": tt.reserved,
				"generic":             "preserved",
			})
			if err == nil {
				t.Fatal("expected reserved external_provenance to be rejected")
			}
			var validationErr *domain.ValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("error = %T, want ValidationError", err)
			}
			if validationErr.Field != "metadata.external_provenance" {
				t.Fatalf("field = %q, want metadata.external_provenance", validationErr.Field)
			}
		})
	}
}

func TestNormalizeUploadAppID(t *testing.T) {
	got, err := normalizeUploadAppID("  app-a  ", "appId")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "app-a" {
		t.Fatalf("appID = %q, want app-a", got)
	}

	got, err = normalizeUploadAppID(" \t ", "appId")
	if err != nil {
		t.Fatalf("unexpected error for blank appID: %v", err)
	}
	if got != "" {
		t.Fatalf("blank appID = %q, want empty", got)
	}

	_, err = normalizeUploadAppID(strings.Repeat("x", 101), "memories[0].appId")
	if err == nil {
		t.Fatal("expected validation error for oversized appID")
	}
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("error = %T, want ValidationError", err)
	}
	if ve.Field != "memories[0].appId" {
		t.Fatalf("field = %q, want memories[0].appId", ve.Field)
	}
}

func TestParseMemoryFilePreservesEntryDefaultAppIDOverride(t *testing.T) {
	file, err := parseMemoryFile([]byte(`{
		"agent_id": "agent-a",
		"appId": "file-app",
		"memories": [
			{"content": "inherits file app"},
			{"content": "explicit empty app", "appId": ""},
			{"content": "explicit null app", "appId": null},
			{"content": "explicit legacy empty app", "app_id": ""},
			{"content": "explicit entry app", "appId": "entry-app"}
		]
	}`), "fallback-agent")
	if err != nil {
		t.Fatalf("parse memory file: %v", err)
	}
	fileAppID, ok := resolveUploadAppID(file.AppID, file.appIDSet, file.AppIDLegacy, file.appIDLegacySet)
	if !ok || fileAppID != "file-app" {
		t.Fatalf("file appID = %q, ok = %v, want file-app/true", fileAppID, ok)
	}

	got := make([]string, 0, len(file.Memories))
	for _, entry := range file.Memories {
		appID := fileAppID
		if entryAppID, ok := resolveUploadAppID(entry.AppID, entry.appIDSet, entry.AppIDLegacy, entry.appIDLegacySet); ok {
			appID = entryAppID
		}
		got = append(got, appID)
	}

	want := []string{"file-app", "", "", "", "entry-app"}
	if len(got) != len(want) {
		t.Fatalf("got %d memories, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("memory[%d] appID = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestParseUploadFileAppIDPrefersExplicitDefaultOverLegacy(t *testing.T) {
	memoryFile, err := parseMemoryFile([]byte(`{
		"agent_id": "agent-a",
		"appId": null,
		"app_id": "legacy-app",
		"memories": [{"content": "uses default app"}]
	}`), "fallback-agent")
	if err != nil {
		t.Fatalf("parse memory file: %v", err)
	}
	appID, ok := resolveUploadAppID(memoryFile.AppID, memoryFile.appIDSet, memoryFile.AppIDLegacy, memoryFile.appIDLegacySet)
	if !ok || appID != "" {
		t.Fatalf("memory file appID = %q, ok = %v, want empty/true", appID, ok)
	}

	sessionFile, err := parseSessionFile([]byte(`{
		"agent_id": "agent-a",
		"session_id": "session-a",
		"appId": "",
		"app_id": "legacy-app",
		"messages": [{"role": "user", "content": "hello"}]
	}`))
	if err != nil {
		t.Fatalf("parse session file: %v", err)
	}
	appID, ok = resolveUploadAppID(sessionFile.AppID, sessionFile.appIDSet, sessionFile.AppIDLegacy, sessionFile.appIDLegacySet)
	if !ok || appID != "" {
		t.Fatalf("session file appID = %q, ok = %v, want empty/true", appID, ok)
	}
}

func TestParseSessionFile(t *testing.T) {
	tests := []struct {
		name     string
		data     string
		wantMsgs int
		wantErr  bool
	}{
		{
			name:     "valid JSON SessionFile",
			data:     `{"agent_id":"a1","session_id":"s1","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"}]}`,
			wantMsgs: 2,
		},
		{
			name:     "JSONL format",
			data:     "{\"role\":\"user\",\"content\":\"hello\"}\n{\"role\":\"assistant\",\"content\":\"hi\"}\n",
			wantMsgs: 2,
		},
		{
			name:     "JSONL with blank lines",
			data:     "{\"role\":\"user\",\"content\":\"hello\"}\n\n{\"role\":\"assistant\",\"content\":\"hi\"}\n\n",
			wantMsgs: 2,
		},
		{
			name:    "empty file",
			data:    "",
			wantErr: true,
		},
		{
			name:    "invalid content",
			data:    "not json at all",
			wantErr: true,
		},
		{
			name:     "session_id that just fits its column",
			data:     `{"session_id":"` + strings.Repeat("é", 100) + `","messages":[{"role":"user","content":"hello"}]}`,
			wantMsgs: 1,
		},
		{
			name:    "session_id too long for its column",
			data:    `{"session_id":"` + strings.Repeat("s", 101) + `","messages":[{"role":"user","content":"hello"}]}`,
			wantErr: true,
		},
		{
			name:    "agent_id too long for its column",
			data:    `{"agent_id":"` + strings.Repeat("a", 101) + `","messages":[{"role":"user","content":"hello"}]}`,
			wantErr: true,
		},
		{
			name:     "JSON SessionFile with empty messages",
			data:     `{"agent_id":"a1","session_id":"s1","messages":[]}`,
			wantMsgs: 0,
		},
		{
			name: "OpenClaw JSONL format",
			data: `{"type":"session","version":3,"id":"abc","timestamp":"2026-03-04T19:24:44.259Z","cwd":"/home/user"}
{"type":"model_change","id":"m1","parentId":null,"timestamp":"2026-03-04T19:24:44.260Z","provider":"anthropic","modelId":"claude-opus-4-6"}
{"type":"message","id":"msg1","parentId":"m1","timestamp":"2026-03-04T19:24:44.263Z","message":{"role":"user","content":[{"type":"text","text":"hello world"}]}}
{"type":"message","id":"msg2","parentId":"msg1","timestamp":"2026-03-04T19:24:45.000Z","message":{"role":"assistant","content":[{"type":"text","text":"hi there"}]}}
{"type":"message","id":"msg3","parentId":"msg2","timestamp":"2026-03-04T19:24:46.000Z","message":{"role":"toolResult","content":[{"type":"text","text":"tool output"}]}}`,
			wantMsgs: 3, // user + assistant + toolResult are all ingested
		},
		{
			name:     "OpenClaw JSONL with multi-block content",
			data:     `{"type":"message","id":"msg1","message":{"role":"assistant","content":[{"type":"thinking","thinking":"let me think"},{"type":"text","text":"first part"},{"type":"text","text":"second part"}]}}`,
			wantMsgs: 1,
		},
		{
			name: "OpenClaw JSONL skips non-message lines gracefully",
			data: `{"type":"session","version":3}
{"type":"custom","customType":"snapshot"}
{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}`,
			wantMsgs: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, err := parseSessionFile([]byte(tt.data))
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(file.Messages) != tt.wantMsgs {
				t.Errorf("got %d messages, want %d", len(file.Messages), tt.wantMsgs)
			}
		})
	}
}

func TestParseMemoryFile(t *testing.T) {
	tests := []struct {
		name            string
		data            string
		fallbackAgentID string
		wantAgentID     string
		wantMemories    int
		wantContent     string
	}{
		{
			name:         "valid JSON memory file",
			data:         `{"agent_id":"a1","memories":[{"content":"fact one"},{"content":"fact two"}]}`,
			wantAgentID:  "a1",
			wantMemories: 2,
		},
		{
			name:            "JSON missing agent_id uses fallback",
			data:            `{"memories":[{"content":"fact"}]}`,
			fallbackAgentID: "fallback",
			wantAgentID:     "fallback",
			wantMemories:    1,
		},
		{
			name:         "markdown plain text",
			data:         "# My Notes\n\nThis is a memory stored as markdown.",
			wantMemories: 1,
			wantContent:  "# My Notes\n\nThis is a memory stored as markdown.",
		},
		{
			name:            "markdown uses fallback agent_id",
			data:            "some plain text memory",
			fallbackAgentID: "agent-x",
			wantAgentID:     "agent-x",
			wantMemories:    1,
			wantContent:     "some plain text memory",
		},
		{
			name:         "empty file yields zero memories",
			data:         "   \n  ",
			wantMemories: 0,
		},
		{
			name:         "JSON with empty memories array falls back to plaintext",
			data:         `{"memories":[]}`,
			wantMemories: 1,
			wantContent:  `{"memories":[]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, err := parseMemoryFile([]byte(tt.data), tt.fallbackAgentID)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(file.Memories) != tt.wantMemories {
				t.Errorf("got %d memories, want %d", len(file.Memories), tt.wantMemories)
			}
			if tt.wantAgentID != "" && file.AgentID != tt.wantAgentID {
				t.Errorf("agentID = %q, want %q", file.AgentID, tt.wantAgentID)
			}
			if tt.wantContent != "" && tt.wantMemories == 1 && file.Memories[0].Content != tt.wantContent {
				t.Errorf("content = %q, want %q", file.Memories[0].Content, tt.wantContent)
			}
		})
	}
}

func TestParseMemoryFileRejectsReservedExternalProvenanceBeforeImport(t *testing.T) {
	entries := make([]MemoryFileEntry, uploadMemoryBatchSize+1)
	for i := range entries {
		entries[i].Content = "safe imported memory"
	}
	entries[uploadMemoryBatchSize].Metadata = map[string]any{
		"external_provenance": map[string]any{
			"schema":            ExternalProvenanceSchema,
			"source_message_id": "message_imported",
		},
	}
	payload, marshalErr := json.Marshal(MemoryFile{AgentID: "agent-a", Memories: entries})
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}

	_, err := parseMemoryFile(payload, "fallback-agent")
	if err == nil {
		t.Fatal("expected memory import with reserved external_provenance to fail")
	}
	wantPath := fmt.Sprintf("memories[%d]", uploadMemoryBatchSize)
	if !strings.Contains(err.Error(), wantPath) {
		t.Fatalf("error = %q, want indexed path %s", err, wantPath)
	}
	var validationErr *domain.ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("error = %T, want ValidationError", err)
	}
	if validationErr.Field != "metadata.external_provenance" {
		t.Fatalf("field = %q, want metadata.external_provenance", validationErr.Field)
	}
}

func TestUploadWorkerRecordActivity(t *testing.T) {
	repo := &activityTenantRepo{count: 1}
	worker := &UploadWorker{activity: NewActivityTracker(repo, nil)}

	worker.recordActivity("tenant-a")

	repo.mu.Lock()
	touchCalls := repo.touchCalls
	countCalls := repo.countCalls
	repo.mu.Unlock()
	if touchCalls != 1 || countCalls != 1 {
		t.Fatalf("calls = touch:%d count:%d, want 1/1", touchCalls, countCalls)
	}
}

func TestUploadWorkerRecordActivityOnlyDoesNotRefresh(t *testing.T) {
	repo := &activityTenantRepo{count: 1}
	worker := &UploadWorker{activity: NewActivityTracker(repo, nil)}

	worker.recordActivityOnly("tenant-a")

	repo.mu.Lock()
	touchCalls := repo.touchCalls
	countCalls := repo.countCalls
	sumCalls := repo.sumCalls
	repo.mu.Unlock()
	if touchCalls != 1 || countCalls != 0 || sumCalls != 0 {
		t.Fatalf("calls = touch:%d count:%d sum:%d, want 1/0/0", touchCalls, countCalls, sumCalls)
	}
}

type uploadMemoryStatsRepo struct {
	memoryRepoMock
	total  int64
	last7d int64
	err    error
}

func (r *uploadMemoryStatsRepo) CountStats(context.Context) (int64, int64, error) {
	return r.total, r.last7d, r.err
}

func TestUploadWorkerRecordMemoryStats(t *testing.T) {
	repo := &activityTenantRepo{count: 1, memoryTotal: 7, memoryLast7d: 3}
	worker := &UploadWorker{activity: NewActivityTracker(repo, nil)}
	memRepo := &uploadMemoryStatsRepo{total: 7, last7d: 3}

	worker.recordMemoryStats(context.Background(), "tenant-a", memRepo)

	repo.mu.Lock()
	upsertCalls := repo.upsertCalls
	touchCalls := repo.touchCalls
	statsTotal := repo.lastStatsTotal
	statsLast7d := repo.lastStatsLast7d
	repo.mu.Unlock()
	if upsertCalls != 1 || touchCalls != 0 || statsTotal != 7 || statsLast7d != 3 {
		t.Fatalf("calls = upsert:%d touch:%d stats:%d/%d, want 1/0/7/3", upsertCalls, touchCalls, statsTotal, statsLast7d)
	}
}

func TestUploadWorkerRecordMemoryStatsFallsBackToActivity(t *testing.T) {
	repo := &activityTenantRepo{count: 1}
	worker := &UploadWorker{activity: NewActivityTracker(repo, nil)}
	memRepo := &uploadMemoryStatsRepo{err: errors.New("count failed")}

	worker.recordMemoryStats(context.Background(), "tenant-a", memRepo)

	repo.mu.Lock()
	upsertCalls := repo.upsertCalls
	touchCalls := repo.touchCalls
	repo.mu.Unlock()
	if upsertCalls != 0 || touchCalls != 1 {
		t.Fatalf("calls = upsert:%d touch:%d, want 0/1", upsertCalls, touchCalls)
	}
}

type uploadTaskStatusRepo struct {
	status   domain.TaskStatus
	errorMsg string
	progress []int
}

func (r *uploadTaskStatusRepo) Create(context.Context, *domain.UploadTask) error { return nil }

func (r *uploadTaskStatusRepo) GetByID(context.Context, string) (*domain.UploadTask, error) {
	return nil, nil
}

func (r *uploadTaskStatusRepo) ListByTenant(context.Context, string) ([]domain.UploadTask, error) {
	return nil, nil
}

func (r *uploadTaskStatusRepo) CountLastDay(context.Context, string, domain.FileType) (int, error) {
	return 0, nil
}

func (r *uploadTaskStatusRepo) UpdateStatus(ctx context.Context, _ string, status domain.TaskStatus, errorMsg string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.status = status
	r.errorMsg = errorMsg
	return nil
}

func (r *uploadTaskStatusRepo) UpdateProgress(ctx context.Context, _ string, done int) error {
	if ctx.Err() == nil {
		r.progress = append(r.progress, done)
	}
	return ctx.Err()
}

func (r *uploadTaskStatusRepo) UpdateTotalChunks(context.Context, string, int) error { return nil }

func (r *uploadTaskStatusRepo) FetchPending(context.Context, int, []string) ([]domain.UploadTask, error) {
	return nil, nil
}

func (r *uploadTaskStatusRepo) ResetProcessing(context.Context, time.Duration) (int64, error) {
	return 0, nil
}

type uploadTenantRepo struct {
	mockTenantRepo
	err error
}

func (r *uploadTenantRepo) GetByID(_ context.Context, id string) (*domain.Tenant, error) {
	if r.err != nil {
		return nil, r.err
	}
	return &domain.Tenant{ID: id, Status: domain.TenantActive}, nil
}

func TestUploadWorkerRetriesWhatCanPassAndKeepsTheFile(t *testing.T) {
	pool := tenant.NewPool(tenant.PoolConfig{TotalLimit: -1})
	defer pool.Close()
	const unreachable = "The Space database could not be reached."

	for name, tt := range map[string]struct {
		tenants      *uploadTenantRepo
		age          time.Duration // of the import
		missing      bool
		attempts     int           // before the last one
		failingSince time.Duration // before the last attempt
		wantStatus   domain.TaskStatus
		wantMessage  string
	}{
		"pool full":                     {&uploadTenantRepo{}, time.Hour, false, 0, 0, domain.TaskPending, unreachable},
		"tenant lookup fails":           {&uploadTenantRepo{err: errors.New("dial tcp 10.0.0.1: refused")}, time.Hour, false, 4, time.Hour, domain.TaskPending, "The Space could not be looked up."},
		"tenant is gone":                {&uploadTenantRepo{err: domain.ErrNotFound}, time.Hour, false, 0, 0, domain.TaskFailed, "The Space no longer exists."},
		"file on another instance":      {&uploadTenantRepo{}, time.Hour, true, 4, time.Hour, domain.TaskPending, ""},
		"short outage, old import":      {&uploadTenantRepo{}, 30 * 24 * time.Hour, false, 3, time.Minute, domain.TaskPending, unreachable},
		"failing for a day":             {&uploadTenantRepo{}, 25 * time.Hour, false, 50, 24 * time.Hour, domain.TaskFailed, unreachable},
		"file missing for a day":        {&uploadTenantRepo{}, 25 * time.Hour, true, 50, 24 * time.Hour, domain.TaskPending, ""},
		"file missing for three days":   {&uploadTenantRepo{}, 73 * time.Hour, true, 50, 72 * time.Hour, domain.TaskFailed, "The uploaded file is no longer available. Upload it again."},
		"very old, restarts in between": {&uploadTenantRepo{}, 8 * 24 * time.Hour, true, 9, time.Hour, domain.TaskFailed, "The uploaded file is no longer available. Upload it again."},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "upload.json")
			if !tt.missing {
				if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			repo := &uploadTaskStatusRepo{}
			worker := &UploadWorker{tasks: repo, tenants: tt.tenants, pool: pool, encryptor: encrypt.NewPlainEncryptor()}
			for range tt.attempts {
				worker.retries.failed("task-a", 0, time.Now().Add(-tt.failingSince), uploadTaskRetry)
			}
			_ = worker.processTask(context.Background(), domain.UploadTask{TaskID: "task-a", TenantID: "tenant-a", FilePath: path, CreatedAt: time.Now().Add(-tt.age)})
			if repo.status != tt.wantStatus || repo.errorMsg != tt.wantMessage {
				t.Fatalf("status = %q with %q, want %q with %q", repo.status, repo.errorMsg, tt.wantStatus, tt.wantMessage)
			}
			_, err := os.Stat(path)
			if kept := err == nil; kept != (!tt.missing && tt.wantStatus == domain.TaskPending) {
				t.Fatalf("file kept = %v", kept)
			}
			waiting, _ := worker.retries.excluded(time.Now())
			if waits := len(waiting) == 1; waits != (tt.wantStatus == domain.TaskPending) {
				t.Fatalf("waits for another attempt = %v", waits)
			}
		})
	}
}

func TestUploadRetriesWaitLongerEachTimeAndAreForgotten(t *testing.T) {
	var retries uploadRetries
	waits := func(at time.Time) bool {
		waiting, _ := retries.excluded(at)
		return len(waiting) == 1
	}
	start := time.Now()
	for i, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		if attempts, since := retries.failed("task-a", 0, start, uploadTaskRetry); attempts != i+1 || since != start {
			t.Fatalf("attempts = %d since %v, want %d", attempts, since, i+1)
		}
		if !waits(start.Add(want-time.Second)) || waits(start.Add(want)) {
			t.Fatalf("attempt %d does not wait %v", i+1, want)
		}
	}
	for range 100 {
		retries.failed("task-a", 0, start, uploadTaskRetry)
	}
	if !waits(start.Add(uploadTaskRetry.max - time.Second)) {
		t.Fatal("many failures end the wait")
	}

	later := start.Add(time.Hour)
	if attempts, since := retries.failed("task-a", 1, later, uploadTaskRetry); attempts != 1 || since != later {
		t.Fatalf("attempts = %d since %v after another instance made progress", attempts, since)
	}
	retries.excluded(later.Add(uploadTaskRetry.max + uploadRetryMemory + time.Second))
	if attempts, _ := retries.failed("task-a", 1, later, uploadTaskRetry); attempts != 1 {
		t.Fatalf("attempts = %d after the import was forgotten", attempts)
	}
	retries.yield("task-b", start)
	if attempts, _ := retries.failed("task-b", 0, start, uploadTaskRetry); attempts != 1 {
		t.Fatalf("giving others a turn counted as a failure: %d", attempts)
	}
}

func TestRunningAndPausedImportsAreExcludedOnlyWhileNeeded(t *testing.T) {
	var retries uploadRetries
	now := time.Now()
	retries.start("running")
	retries.yield("paused", now)
	if waiting, all := retries.excluded(now); len(waiting) != 2 || len(all) != 2 {
		t.Fatalf("excluded %v and %v, want both imports", waiting, all)
	}
	retries.finish("running")
	// A paused import is healthy. After its wait it goes in the order of the queue.
	if waiting, all := retries.excluded(now.Add(uploadRetryBase)); len(waiting) != 0 || len(all) != 0 {
		t.Fatalf("excluded %v and %v, want none", waiting, all)
	}
}

func TestUploadWorkerRunReturnsAfterStop(t *testing.T) {
	worker := NewUploadWorker(&uploadTaskStatusRepo{}, nil, nil, nil, nil, "", 0, 0, false, ModeSmart, nil, 1, nil, nil)
	done := make(chan error, 1)
	go func() { done <- worker.Run(context.Background()) }()
	worker.Stop()
	worker.Stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not return after Stop()")
	}
}

type claimRepo struct {
	uploadTaskStatusRepo
	pending []string
}

func (r *claimRepo) FetchPending(_ context.Context, limit int, exclude []string) ([]domain.UploadTask, error) {
	var tasks []domain.UploadTask
	r.pending = slices.DeleteFunc(r.pending, func(id string) bool {
		if len(tasks) == limit || slices.Contains(exclude, id) {
			return false
		}
		tasks = append(tasks, domain.UploadTask{TaskID: id})
		return true
	})
	return tasks, nil
}

func TestFailedImportsGetOnlyTheSlotsOthersLeaveFree(t *testing.T) {
	repo := &claimRepo{}
	worker := &UploadWorker{tasks: repo}
	past := time.Now().Add(-time.Hour)
	for i := range 20 { // the oldest, and all due again
		id := fmt.Sprint("failed-", i)
		repo.pending = append(repo.pending, id)
		worker.retries.failed(id, 0, past, uploadTaskRetry)
	}
	repo.pending = append(repo.pending, "waiting", "new-1", "new-2")
	worker.retries.failed("waiting", 0, time.Now(), uploadTaskRetry)

	tasks, err := worker.claim(context.Background(), 5)
	if err != nil || len(tasks) != 5 || tasks[0].TaskID != "new-1" || tasks[1].TaskID != "new-2" {
		t.Fatalf("claimed %v, error %v, want the new imports first", tasks, err)
	}
	for _, task := range tasks[2:] {
		if !strings.HasPrefix(task.TaskID, "failed-") {
			t.Fatalf("claimed %s, want imports that are due again", task.TaskID)
		}
	}
}

func TestNothingAppliedMeansThePartCanBeImportedAgain(t *testing.T) {
	added := []MemoryChange{{Type: MemoryChangeAdd, MemoryID: "m"}}
	for name, tt := range map[string]struct {
		result IngestResult
		want   bool
	}{
		"extraction failed":     {IngestResult{Status: "failed"}, true},
		"reconciliation failed": {IngestResult{Status: "partial", Warnings: 1}, true},
		"nothing to remember":   {IngestResult{Status: "complete"}, false},
		"complete":              {IngestResult{Status: "complete", Changes: added}, false},
		"some facts failed":     {IngestResult{Status: "complete", Changes: added, Warnings: 1}, false},
		"only a delete applied": {IngestResult{Status: "partial", Changes: []MemoryChange{{Type: MemoryChangeDelete, MemoryID: "m"}}, Warnings: 1}, false},
	} {
		if got := tt.result.NothingApplied(); got != tt.want {
			t.Errorf("%s: NothingApplied() = %v, want %v", name, got, tt.want)
		}
	}
}

func TestIncompleteImportStaysMarkedToItsEnd(t *testing.T) {
	repo := &uploadTaskStatusRepo{}
	worker := &UploadWorker{tasks: repo}
	ctx, task := context.Background(), domain.UploadTask{TaskID: "task-a"}
	if err := worker.markIncomplete(ctx, &task, 0, 3, 1, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if repo.status != domain.TaskProcessing || repo.errorMsg != uploadIncompleteNote {
		t.Fatalf("status %q with %q", repo.status, repo.errorMsg)
	}
	next := func() domain.UploadTask { return domain.UploadTask{TaskID: "task-a", ErrorMsg: repo.errorMsg} }
	if err := worker.pauseTask(ctx, next(), 1, 3, slog.Default()); err != nil || repo.errorMsg != uploadIncompleteNote {
		t.Fatalf("after a pause: %q, %v", repo.errorMsg, err)
	}
	want := "Imported 1 of 3 parts. The next part failed. " + uploadIncompleteNote
	if err := worker.retryPart(ctx, next(), 1, 3, errors.New("db down"), slog.Default()); err != nil || repo.errorMsg != want {
		t.Fatalf("after a failure: %q, %v", repo.errorMsg, err)
	}
	if got := incompleteNote(next()); got != uploadIncompleteNote {
		t.Fatalf("at the end: %q", got)
	}
}

func TestInterruptedImportStaysMarkedWhenItCannotStart(t *testing.T) {
	for name, tt := range map[string]struct {
		fileType domain.FileType
		done     int
		want     string
	}{
		"session part in doubt":   {domain.FileTypeSession, 2, uploadIncompleteNote},
		"nothing was started":     {domain.FileTypeSession, 0, ""},
		"memory parts are atomic": {domain.FileTypeMemory, 2, ""},
	} {
		repo := &uploadTaskStatusRepo{}
		worker := &UploadWorker{tasks: repo, tenants: &uploadTenantRepo{}}
		// The file is on another instance.
		_ = worker.processTask(context.Background(), domain.UploadTask{
			TaskID: "task-a", FileType: tt.fileType, DoneChunks: tt.done, ErrorMsg: domain.UploadInterruptedNote,
			FilePath: filepath.Join(t.TempDir(), "missing.json"), CreatedAt: time.Now(),
		})
		if repo.status != domain.TaskPending || repo.errorMsg != tt.want {
			t.Errorf("%s: status %q with %q, want pending with %q", name, repo.status, repo.errorMsg, tt.want)
		}
	}
}

func TestCanceledImportStillRecordsItsState(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	task := domain.UploadTask{TaskID: "task-a"}
	for name, tt := range map[string]struct {
		run      func(*UploadWorker) error
		status   domain.TaskStatus
		progress int
	}{
		"part":  {func(w *UploadWorker) error { return w.retryPart(canceled, task, 1, 3, canceled.Err(), slog.Default()) }, domain.TaskPending, 1},
		"pause": {func(w *UploadWorker) error { return w.pauseTask(canceled, task, 1, 3, slog.Default()) }, domain.TaskPending, 0},
		"end":   {func(w *UploadWorker) error { return w.failTask(canceled, task, errors.New("invalid"), slog.Default()) }, domain.TaskFailed, 0},
	} {
		repo := &uploadTaskStatusRepo{}
		_ = tt.run(&UploadWorker{tasks: repo})
		if repo.status != tt.status {
			t.Errorf("%s: status = %q, want %q", name, repo.status, tt.status)
		}
		if tt.progress > 0 && !slices.Equal(repo.progress, []int{tt.progress}) {
			t.Errorf("%s: progress = %v, want %d", name, repo.progress, tt.progress)
		}
	}
	ctx, done := uploadStatusContext(canceled)
	defer done()
	if deadline, bounded := ctx.Deadline(); !bounded || time.Until(deadline) > 3*time.Second {
		t.Fatal("a stopping process does not wait that long")
	}
}

type storedMemoryRepo struct{ memoryRepoMock }

func (r *storedMemoryRepo) Create(_ context.Context, mem *domain.Memory) error {
	r.createCalls = append(r.createCalls, mem)
	if len(r.createCalls) > 1 && mem.ID == r.createCalls[0].ID {
		return fmt.Errorf("create memory: %w", domain.ErrDuplicateKey)
	}
	return nil
}

func TestRawPartThatIsAlreadyStoredCounts(t *testing.T) {
	repo := &storedMemoryRepo{}
	svc := NewIngestService(repo, nil, nil, "", ModeRaw)
	request := IngestRequest{Messages: makeMessages(1), Mode: ModeRaw, RawMemoryID: uploadMemoryID("task-a", 0)}
	for attempt := range 2 {
		result, err := svc.Ingest(context.Background(), "agent", request)
		if err != nil || result.NothingApplied() {
			t.Fatalf("attempt %d: %+v, %v", attempt+1, result, err)
		}
	}
	if repo.createCalls[1].ID != request.RawMemoryID || uploadMemoryID("task-a", 1) == request.RawMemoryID || uploadMemoryID("task-b", 0) == request.RawMemoryID {
		t.Fatal("the ID does not belong to exactly one part of one import")
	}
}

func TestInvalidDataIsNotRetried(t *testing.T) {
	for err, want := range map[error]bool{
		&mysql.MySQLError{Number: 1406}: true,
		&mysql.MySQLError{Number: 8025}: true,  // over the TiDB entry size
		&mysql.MySQLError{Number: 1213}: false, // deadlock
		&mysql.MySQLError{Number: 9005}: false, // region unavailable
		context.DeadlineExceeded:        false,
	} {
		if got := isInvalidDataError(fmt.Errorf("bulk insert: %w", err)); got != want {
			t.Errorf("isInvalidDataError(%v) = %v", err, got)
		}
	}
}

func makeMessages(n int) []IngestMessage {
	msgs := make([]IngestMessage, n)
	for i := range msgs {
		msgs[i] = IngestMessage{Role: "user", Content: "msg"}
	}
	return msgs
}
