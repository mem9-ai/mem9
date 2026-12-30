package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qiffang/mnemos/server/internal/domain"
)

func manyValues(prefix, value string, n int, suffix string) string {
	return prefix + strings.TrimSuffix(strings.Repeat(value+",", n), ",") + suffix
}

func writeUpload(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "upload.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestJSONElements(t *testing.T) {
	for data, want := range map[string]int{
		``:                                    0,
		"# Notes, with [brackets] and {more}": 0,
		`"a,b"`:                               0,
		`{}`:                                  1,
		` {"a":1,"b":[1,2,3]}`:                5,
		`{"a":"x,[{\",[","b":"\\"}`:           2,
		"{\"a\":1}\n{\"b\":[1,2,3]}":          1, // only the first document
		`{"memories":[{},{},{}`:               7, // broken
		`{"a":"never closed,,,`:               1,
		`]`:                                   0,
	} {
		if got := jsonElements([]byte(data)); got != want {
			t.Errorf("jsonElements(%q) = %d, want %d", data, got, want)
		}
	}
}

func TestUploadCheckerRefusesWhatDecodesIntoTooMuch(t *testing.T) {
	const n = maxUploadElements/2 + 1
	line := `{"role":"user","content":"hi"}` + "\n"
	for name, tt := range map[string]struct {
		fileType domain.FileType
		content  string
		refused  string
	}{
		"empty memories":          {domain.FileTypeMemory, manyValues(`{"memories":[`, `{}`, n, `]}`), "JSON values"},
		"other spelling":          {domain.FileTypeMemory, manyValues(`{"MEMORIES":[`, `{}`, n, `]}`), "JSON values"},
		"broken at the end":       {domain.FileTypeMemory, manyValues(`{"memories":[`, `{}`, n, ``), "JSON values"},
		"nested metadata":         {domain.FileTypeMemory, manyValues(`{"memories":[{"content":"a","metadata":{"a":[`, `[]`, n, `]}}]}`), "JSON values"},
		"empty messages":          {domain.FileTypeSession, manyValues(`{"messages":[`, `{}`, n, `]}`), "JSON values"},
		"one line of a session":   {domain.FileTypeSession, line + manyValues(`{"role":[`, `[]`, n, `]}`), "JSON values"},
		"too many memories":       {domain.FileTypeMemory, manyValues(`{"memories":[`, `{"content":"a"}`, maxUploadMemories+1, `]}`), "has 10001 memories, the limit is 10000"},
		"most memories":           {domain.FileTypeMemory, manyValues(`{"memories":[`, `{"content":"a","tags":["b"]}`, maxUploadMemories, `]}`), ""},
		"most messages":           {domain.FileTypeSession, strings.Repeat(line, maxSessionMessages), ""},
		"too many messages":       {domain.FileTypeSession, strings.Repeat(line, maxSessionMessages+1), "has 10001 messages, the limit is 10000"},
		"too much text":           {domain.FileTypeSession, line + `{"role":"user","content":"` + strings.Repeat("é", maxSessionText) + `"}`, "has 1000010 characters of conversation, the limit is 1000000"},
		"too much text in a role": {domain.FileTypeSession, `{"role":"` + strings.Repeat("a", maxSessionText) + `","content":"b"}`, "has 1000001 characters"},
		"tool output and injected memories do not count": {domain.FileTypeSession, line + `{"role":"tool","content":"` + strings.Repeat("a", maxSessionText) + `"}` + "\n" +
			`{"role":"user","content":"<relevant-memories>` + strings.Repeat("a", maxSessionText) + `</relevant-memories>hi"}`, ""},
		"plain text": {domain.FileTypeMemory, strings.Repeat("a, b, [c], {d}\n", maxUploadElements/2), ""},
		"broken":     {domain.FileTypeMemory, `{"memories":[`, ""}, // Its import fails with the reason.
	} {
		t.Run(name, func(t *testing.T) {
			checker := NewUploadChecker(nil, true)
			err := checker.Check(context.Background(), writeUpload(t, tt.content), tt.fileType)
			if tt.refused == "" && err != nil {
				t.Fatalf("error = %v", err)
			}
			if tt.refused != "" && (!errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), tt.refused)) {
				t.Fatalf("error = %v, want one about %q", err, tt.refused)
			}
			if len(checker.slots) != 0 {
				t.Fatal("the slot is still taken")
			}
		})
	}
}

func TestLargeUploadsWaitForASlot(t *testing.T) {
	large := map[string]string{
		"size":   strings.Repeat("a", largeUploadBytes+1),
		"values": manyValues(`{"memories":[{"metadata":{"a":[`, `1`, largeUploadElements+1, `]}}]}`),
	}
	checker := NewUploadChecker(nil, true)
	for range largeUploadSlots {
		checker.slots <- struct{}{}
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, content := range large {
		if err := checker.Check(canceled, writeUpload(t, content), domain.FileTypeMemory); !errors.Is(err, ErrUploadBusy) {
			t.Fatalf("%s: error = %v, want busy", name, err)
		}
	}
	if err := checker.Check(canceled, writeUpload(t, `{"memories":[{"content":"a"}]}`), domain.FileTypeMemory); err != nil {
		t.Fatalf("a small file waits too: %v", err)
	}
	<-checker.slots
	for name, content := range large {
		if err := checker.Check(context.Background(), writeUpload(t, content), domain.FileTypeMemory); err != nil {
			t.Fatalf("%s: error = %v with a free slot", name, err)
		}
	}
}

func TestUploadWorkerPostponesLargeImports(t *testing.T) {
	repo := &uploadTaskStatusRepo{}
	worker := NewUploadWorker(repo, &uploadTenantRepo{err: domain.ErrNotFound}, nil, nil, nil, "", 0, 0, false, ModeSmart, nil, 5, nil, nil)
	path := writeUpload(t, strings.Repeat("a", largeUploadBytes+1))
	task := domain.UploadTask{TaskID: "large", FilePath: path, FileType: domain.FileTypeMemory, ErrorMsg: uploadIncompleteNote}
	for range largeUploadSlots {
		worker.large <- struct{}{}
	}
	worker.retries.failed("large", 0, time.Now(), uploadTaskRetry)

	if err := worker.processTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if repo.status != domain.TaskPending || repo.errorMsg != uploadIncompleteNote {
		t.Fatalf("status = %q with %q, want pending with its note", repo.status, repo.errorMsg)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the file is gone: %v", err)
	}
	if attempts, _ := worker.retries.failed("large", 0, time.Now(), uploadTaskRetry); attempts != 2 {
		t.Fatalf("attempts = %d, want the earlier failure kept and the wait not counted", attempts)
	}

	<-worker.large
	_ = worker.processTask(context.Background(), task)
	if repo.status != domain.TaskFailed || len(worker.large) != largeUploadSlots-1 {
		t.Fatalf("status = %q with %d slots taken, want it to run and give its slot back", repo.status, len(worker.large))
	}
}

func TestPostponedImportsGoAfterOthers(t *testing.T) {
	var retries uploadRetries
	now := time.Now()
	retries.postpone("large", now)
	if waiting, all := retries.excluded(now); len(waiting) != 1 || len(all) != 1 {
		t.Fatalf("excluded %v and %v, want the import", waiting, all)
	}
	if waiting, all := retries.excluded(now.Add(uploadRetryBase)); len(waiting) != 0 || len(all) != 1 {
		t.Fatalf("excluded %v and %v, want it to run only when others leave a slot", waiting, all)
	}
}

func TestUploadWorkerFailsAQueuedFileThatIsUnsafeToDecode(t *testing.T) {
	repo := &uploadTaskStatusRepo{}
	worker := NewUploadWorker(repo, nil, nil, nil, nil, "", 0, 0, false, ModeSmart, nil, 5, nil, nil)
	path := writeUpload(t, manyValues(`{"memories":[`, `{}`, maxUploadElements, `]}`))
	if err := worker.processTask(context.Background(), domain.UploadTask{TaskID: "a", FilePath: path, FileType: domain.FileTypeMemory}); err == nil {
		t.Fatal("the import did not fail")
	}
	if repo.status != domain.TaskFailed || !strings.Contains(repo.errorMsg, "too many JSON values") {
		t.Fatalf("status = %q with %q", repo.status, repo.errorMsg)
	}
}

// FuzzJSONElements checks the count against the real decoder.
func FuzzJSONElements(f *testing.F) {
	f.Add([]byte(`{"a":[1,{"b":"\"},["}],"c":null}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if values := decodedValues(data); values > jsonElements(data)+1 && bytes.ContainsAny(bytes.TrimSpace(data)[:1], "{[") {
			t.Fatalf("%q has %d values, counted %d", data, values, jsonElements(data))
		}
	})
}

func decodedValues(data []byte) int {
	var root any
	if json.Unmarshal(data, &root) != nil {
		return 0
	}
	var count func(any) int
	count = func(value any) int {
		n := 1
		switch v := value.(type) {
		case []any:
			for _, item := range v {
				n += count(item)
			}
		case map[string]any:
			for _, item := range v {
				n += count(item)
			}
		}
		return n
	}
	return count(root)
}

func TestSessionsWithoutAnLLMHaveNoLimitsOfTheirOwn(t *testing.T) {
	tasks := &countingUploadTasks{sessions: 50}
	checker := NewUploadChecker(tasks, false)
	checker.SetDailyLimits(UploadDailyLimits{Space: 100, Sessions: 50})
	path := writeUpload(t, strings.Repeat(`{"role":"user","content":"hi"}`+"\n", maxSessionMessages+1))
	if err := checker.Check(context.Background(), path, domain.FileTypeSession); err != nil {
		t.Fatal(err)
	}
	if err := checker.Create(context.Background(), &domain.UploadTask{TenantID: "a", FileType: domain.FileTypeSession}); err != nil {
		t.Fatal(err)
	}
}

// countingUploadTasks counts like the database: tasks of the Space space, and
// sessions of all Spaces.
type countingUploadTasks struct {
	uploadTaskStatusRepo
	mu       sync.Mutex
	space    int
	sessions int
	err      error
	created  int
}

func (r *countingUploadTasks) CountLastDay(_ context.Context, tenantID string, fileType domain.FileType) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case tenantID == "a" && fileType == "":
		return r.space, r.err
	case tenantID == "" && fileType == domain.FileTypeSession:
		return r.sessions, r.err
	}
	return 0, errors.New("unexpected count")
}

func (r *countingUploadTasks) Create(_ context.Context, task *domain.UploadTask) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.created++
	r.space++
	if task.FileType == domain.FileTypeSession {
		r.sessions++
	}
	return nil
}

func TestDailyLimits(t *testing.T) {
	limits := UploadDailyLimits{Space: 100, Sessions: 50}
	for name, tt := range map[string]struct {
		limits          UploadDailyLimits
		space, sessions int
		fileType        domain.FileType
		refused         string
	}{
		"below both":                     {limits, 99, 49, domain.FileTypeSession, ""},
		"Space limit":                    {limits, 100, 0, domain.FileTypeMemory, "This Space has reached its limit of 100 imports"},
		"session limit":                  {limits, 0, 50, domain.FileTypeSession, "The server has reached its limit of session imports"},
		"sessions do not block memories": {limits, 0, 50, domain.FileTypeMemory, ""},
		"no limits":                      {UploadDailyLimits{}, 1000, 1000, domain.FileTypeSession, ""},
	} {
		t.Run(name, func(t *testing.T) {
			tasks := &countingUploadTasks{space: tt.space, sessions: tt.sessions}
			checker := NewUploadChecker(tasks, true)
			checker.SetDailyLimits(tt.limits)
			err := checker.Create(context.Background(), &domain.UploadTask{TenantID: "a", FileType: tt.fileType})
			var limitErr *UploadDailyLimitError
			if refused := errors.As(err, &limitErr); refused != (tt.refused != "") || refused && !strings.Contains(err.Error(), tt.refused) || !refused && err != nil {
				t.Fatalf("error = %v, want %q", err, tt.refused)
			}
			if tasks.created == 1 != (tt.refused == "") {
				t.Fatalf("created %d tasks", tasks.created)
			}
		})
	}
}

func TestDailyLimitHoldsForParallelUploads(t *testing.T) {
	tasks := &countingUploadTasks{space: 98}
	checker := NewUploadChecker(tasks, true)
	checker.SetDailyLimits(UploadDailyLimits{Space: 100})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			_ = checker.Create(context.Background(), &domain.UploadTask{TenantID: "a", FileType: domain.FileTypeMemory})
		})
	}
	wg.Wait()
	if tasks.created != 2 {
		t.Fatalf("created %d tasks, want the 2 that were left", tasks.created)
	}
}

func TestUploadIsRefusedWhenItCannotBeCounted(t *testing.T) {
	tasks := &countingUploadTasks{err: errors.New("database is down")}
	checker := NewUploadChecker(tasks, true)
	checker.SetDailyLimits(UploadDailyLimits{Space: 100})
	if err := checker.Create(context.Background(), &domain.UploadTask{TenantID: "a"}); !errors.Is(err, tasks.err) || tasks.created != 0 {
		t.Fatalf("error = %v with %d tasks created", err, tasks.created)
	}
	checker.queue <- struct{}{} // another upload is stuck
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := checker.Create(ctx, &domain.UploadTask{TenantID: "a"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want it to stop waiting", err)
	}
}

func TestSessionPartGivesUpAfterAFewAttempts(t *testing.T) {
	for fileType, want := range map[domain.FileType]domain.TaskStatus{
		domain.FileTypeSession: domain.TaskFailed,
		domain.FileTypeMemory:  domain.TaskPending,
	} {
		repo := &uploadTaskStatusRepo{}
		worker := &UploadWorker{tasks: repo}
		task := domain.UploadTask{TaskID: "a", FileType: fileType, FilePath: writeUpload(t, "{}"), CreatedAt: time.Now()}
		for attempt := 1; attempt <= 5; attempt++ {
			if attempt > 1 && repo.status != domain.TaskPending {
				t.Fatalf("%s: gave up after %d attempts", fileType, attempt-1)
			}
			_ = worker.retryPart(context.Background(), task, 0, 3, errors.New("LLM is down"), slog.Default())
		}
		if repo.status != want {
			t.Fatalf("%s: status = %q after 5 attempts, want %q", fileType, repo.status, want)
		}
	}
	var retries uploadRetries
	now, waited := time.Now(), time.Duration(0)
	for range uploadSessionPartRetry.attempts - 1 {
		retries.failed("a", 0, now, uploadSessionPartRetry)
		waited += retries.tasks["a"].until.Sub(now)
	}
	if waited != 130*time.Minute {
		t.Fatalf("the attempts are spread over %v, want 2h10m", waited)
	}
}
