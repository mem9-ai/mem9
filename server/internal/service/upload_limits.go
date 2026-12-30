package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"time"
	"unicode/utf8"

	"github.com/qiffang/mnemos/server/internal/domain"
	"github.com/qiffang/mnemos/server/internal/repository"
)

// A small file can need hundreds of times its size once it is decoded: each {} in it
// becomes a struct. These limits bound what one import and all imports together hold
// in memory.
const (
	// maxUploadElements bounds the elements of one JSON document: the whole file, or
	// one line of a JSONL file.
	maxUploadElements = 500_000
	maxUploadMemories = 10_000

	// A file above either value is large, and only largeUploadSlots of them are in
	// memory at once.
	largeUploadBytes    = 4 << 20
	largeUploadElements = 20_000
	largeUploadSlots    = 2

	// maxSessionMessages and maxSessionText bound the LLM calls of one session import
	// and their size.
	maxSessionMessages = 10_000
	maxSessionText     = 1_000_000

	// uploadCountWait bounds the wait for other uploads and for the count, and
	// uploadCreateWait the insert, so that a slow database does not hold requests.
	uploadCountWait  = 3 * time.Second
	uploadCreateWait = 10 * time.Second

	// uploadCheckWait is how long a request waits for one of the slots.
	uploadCheckWait = 10 * time.Second
)

// ErrUploadBusy means that too many large files are in memory. It passes.
var ErrUploadBusy = errors.New("too many large imports at once")

// UploadDailyLimitError refuses an import. Its text is for the customer.
type UploadDailyLimitError struct{ message string }

func (e *UploadDailyLimitError) Error() string { return e.message }

// UploadDailyLimits bound the imports of 24 hours. Imports are not metered, and
// anyone can create Spaces, so only the limit for all Spaces bounds what session
// imports cost. Zero is no limit.
type UploadDailyLimits struct {
	Space    int // imports of one Space
	Sessions int // session imports of all Spaces
}

// UploadChecker decides which files are queued. It has its own slots, because the
// imports of the worker hold theirs for minutes.
type UploadChecker struct {
	tasks   repository.UploadTaskRepo
	usesLLM bool
	limits  UploadDailyLimits
	slots   chan struct{}
	queue   chan struct{} // held from the count to the insert
}

// NewUploadChecker returns a checker without daily limits. Without an LLM, session
// imports cost no calls and get no limits of their own.
func NewUploadChecker(tasks repository.UploadTaskRepo, usesLLM bool) *UploadChecker {
	return &UploadChecker{
		tasks:   tasks,
		usesLLM: usesLLM,
		slots:   make(chan struct{}, largeUploadSlots),
		queue:   make(chan struct{}, 1),
	}
}

func (c *UploadChecker) SetDailyLimits(limits UploadDailyLimits) { c.limits = limits }

// Create queues a task unless a daily limit is reached. Other instances count at the
// same time, so each of them can exceed a limit by one.
func (c *UploadChecker) Create(ctx context.Context, task *domain.UploadTask) error {
	countCtx, cancel := context.WithTimeout(ctx, uploadCountWait)
	defer cancel()
	select {
	case c.queue <- struct{}{}:
		defer func() { <-c.queue }()
	case <-countCtx.Done():
		return fmt.Errorf("wait to queue an import: %w", countCtx.Err())
	}
	if limit := c.limits.Space; limit > 0 {
		count, err := c.tasks.CountLastDay(countCtx, task.TenantID, "")
		if err != nil {
			return err
		}
		if count >= limit {
			return &UploadDailyLimitError{fmt.Sprintf("This Space has reached its limit of %d imports in 24 hours. Try again later.", limit)}
		}
	}
	if limit := c.limits.Sessions; limit > 0 && c.usesLLM && task.FileType == domain.FileTypeSession {
		count, err := c.tasks.CountLastDay(countCtx, "", domain.FileTypeSession)
		if err != nil {
			return err
		}
		if count >= limit {
			return &UploadDailyLimitError{"The server has reached its limit of session imports in 24 hours. Try again later."}
		}
	}
	createCtx, cancelCreate := context.WithTimeout(ctx, uploadCreateWait)
	defer cancelCreate()
	return c.tasks.Create(createCtx, task)
}

// Check returns a validation error for a file over a limit and ErrUploadBusy if it
// cannot look at the file now. A file that cannot be parsed passes: its import fails
// with the reason.
func (c *UploadChecker) Check(ctx context.Context, path string, fileType domain.FileType) error {
	ctx, cancel := context.WithTimeout(ctx, uploadCheckWait)
	defer cancel()
	data, release, err := readUpload(path, fileType, c.slots, ctx.Done())
	if err != nil {
		return err
	}
	defer release()
	if fileType == domain.FileTypeSession {
		if !c.usesLLM {
			return nil
		}
		file, err := parseSessionFile(data)
		if err != nil {
			return nil
		}
		return checkSession(file.Messages)
	}
	file, err := parseMemoryFile(data, "")
	if err == nil && len(file.Memories) > maxUploadMemories {
		return &domain.ValidationError{Field: "file", Message: fmt.Sprintf("has %d memories, the limit is %d; split it into smaller files", len(file.Memories), maxUploadMemories)}
	}
	return nil
}

// checkSession counts only text that reaches the LLM. Most of an agent transcript is
// tool output, which does not.
func checkSession(messages []IngestMessage) error {
	if len(messages) > maxSessionMessages {
		return &domain.ValidationError{Field: "file", Message: fmt.Sprintf("has %d messages, the limit is %d; split it into smaller files", len(messages), maxSessionMessages)}
	}
	text := 0
	for _, message := range blankToolMessages(stripInjectedContext(messages)) {
		if message.Content != "" {
			// The LLM sees the role of each message too, and a role can have any length.
			text += utf8.RuneCountInString(message.Role) + utf8.RuneCountInString(message.Content)
		}
	}
	if text > maxSessionText {
		return &domain.ValidationError{Field: "file", Message: fmt.Sprintf("has %d characters of conversation, the limit is %d, not counting tool output; split it into smaller files", text, maxSessionText)}
	}
	return nil
}

// readUpload reads a file that is safe to decode. A large file takes one of slots,
// and the caller must call release when its content is no longer in use. Without a
// free slot it waits until giveUp is closed, or not at all if giveUp is nil, and
// returns ErrUploadBusy.
func readUpload(path string, fileType domain.FileType, slots chan struct{}, giveUp <-chan struct{}) (data []byte, release func(), err error) {
	held := false
	free := func() {
		if held {
			held = false
			<-slots
		}
	}
	defer func() {
		if err != nil {
			free()
		}
	}()
	take := func() error {
		select {
		case slots <- struct{}{}:
			held = true
			return nil
		default:
		}
		if giveUp == nil {
			return ErrUploadBusy
		}
		select {
		case slots <- struct{}{}:
			held = true
			return nil
		case <-giveUp:
			return ErrUploadBusy
		}
	}

	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if info.Size() > largeUploadBytes {
		if err := take(); err != nil {
			return nil, nil, err
		}
	}
	data, err = os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	elements := uploadElements(data, fileType)
	if elements > maxUploadElements {
		return nil, nil, &domain.ValidationError{Field: "file", Message: fmt.Sprintf("has more than %d JSON values; split it into smaller files", maxUploadElements)}
	}
	if !held && elements > largeUploadElements {
		if err := take(); err != nil {
			return nil, nil, err
		}
	}
	return data, free, nil
}

// uploadElements returns the elements of the largest JSON document that decoding the
// file can build. The parsers try the whole file first, and for a session then every
// line.
func uploadElements(data []byte, fileType domain.FileType) int {
	most := jsonElements(data)
	if fileType == domain.FileTypeSession {
		for line := range bytes.Lines(data) {
			most = max(most, jsonElements(line))
		}
	}
	return most
}

// jsonElements counts the commas and opening brackets outside strings in the object
// or array that data starts with. It has at most one value more than that. Counting
// needs no memory. A broken document counts too, because the decoder can build it up
// to the error. Other data counts as 0.
func jsonElements(data []byte) int {
	data = bytes.TrimLeft(data, " \t\r\n")
	if len(data) == 0 || data[0] != '{' && data[0] != '[' {
		return 0
	}
	elements, depth := 0, 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '"':
			for i++; i < len(data) && data[i] != '"'; i++ {
				if data[i] == '\\' {
					i++
				}
			}
		case ',':
			elements++
		case '{', '[':
			elements++
			depth++
		case '}', ']':
			if depth--; depth == 0 {
				return elements
			}
		}
	}
	return elements
}
