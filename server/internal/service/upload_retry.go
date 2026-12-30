package service

import (
	"sync"
	"time"
)

const (
	uploadRetryBase = 30 * time.Second
	// uploadRetryLimit is how long an import may fail on this instance without any
	// progress before it ends.
	uploadRetryLimit = 24 * time.Hour
	// uploadMissingLimit is the same for an import whose file is not here. It is
	// longer, because another instance may have the file and be busy.
	uploadMissingLimit = 72 * time.Hour
	// uploadAgeLimit ends imports that fail although restarts keep clearing the
	// memory of this instance. uploadAgeMinAttempts keeps a short outage from ending
	// an old import.
	uploadAgeLimit       = 7 * 24 * time.Hour
	uploadAgeMinAttempts = 10
	// uploadRetryMemory is how long an import that is due may stay unclaimed here
	// before it is forgotten, because another instance finished it.
	uploadRetryMemory = 48 * time.Hour
	// maxUploadsExcluded bounds the exclusion list of one query, far above any
	// expected number of failing imports. Beyond it, failing imports can take slots
	// before new ones again.
	maxUploadsExcluded = 10_000
)

// uploadRetryPolicy says how long an import waits after a failure. The wait doubles
// each time from first up to max.
type uploadRetryPolicy struct {
	first, max time.Duration
	attempts   int // without progress on this instance; 0 is no limit
}

var (
	uploadTaskRetry = uploadRetryPolicy{first: uploadRetryBase, max: 5 * time.Minute}
	uploadPartRetry = uploadRetryPolicy{first: uploadRetryBase, max: time.Hour}
	// Each attempt of a session part can cost LLM calls, so there are only a few.
	// They still outlast a provider outage of two hours.
	uploadSessionPartRetry = uploadRetryPolicy{first: 10 * time.Minute, max: time.Hour, attempts: 5}
)

// uploadRetries remembers which imports failed on this instance and when they may
// run again. It is not stored: another instance may have the file or the
// connection this one lacks, and after a restart one early attempt does no harm.
type uploadRetries struct {
	mu      sync.Mutex
	tasks   map[string]uploadRetry
	running map[string]struct{}
}

type uploadRetry struct {
	attempts int
	since    time.Time // first failure without progress since
	done     int       // recorded parts at that time
	until    time.Time
	last     bool // others go first even when it is due
}

// failed records a failed attempt of an import with done recorded parts, and
// reports how often and since when it has failed without progress. Another instance
// may be the one that makes progress.
func (q *uploadRetries) failed(taskID string, done int, now time.Time, policy uploadRetryPolicy) (attempts int, since time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	retry := q.tasks[taskID]
	if retry.attempts == 0 || retry.done != done {
		retry = uploadRetry{since: now, done: done}
	}
	retry.attempts++
	retry.until = now.Add(min(policy.first<<min(retry.attempts-1, 10), policy.max))
	q.set(taskID, retry)
	return retry.attempts, retry.since
}

// yield lets other imports go first without counting a failure.
func (q *uploadRetries) yield(taskID string, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.set(taskID, uploadRetry{until: now.Add(uploadRetryBase)})
}

// postpone makes an import that must wait for memory go after all others, so that
// many of them cannot take every slot again and again. It keeps earlier failures.
func (q *uploadRetries) postpone(taskID string, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	retry := q.tasks[taskID]
	retry.until, retry.last = now.Add(uploadRetryBase), true
	q.set(taskID, retry)
}

func (q *uploadRetries) set(taskID string, retry uploadRetry) {
	if q.tasks == nil {
		q.tasks = make(map[string]uploadRetry)
	}
	q.tasks[taskID] = retry
}

func (q *uploadRetries) forget(taskID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.tasks, taskID)
}

// start and finish keep an import that runs here from being claimed here again. An
// instance with an older version may put it back into the queue meanwhile.
func (q *uploadRetries) start(taskID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running == nil {
		q.running = make(map[string]struct{})
	}
	q.running[taskID] = struct{}{}
}

func (q *uploadRetries) finish(taskID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.running, taskID)
}

// excluded returns the imports that run here or must wait, and those together with
// all that failed here. A claim leaves out the longer list first, so that others go
// before second attempts.
func (q *uploadRetries) excluded(now time.Time) (waiting, all []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for id := range q.running {
		waiting, all = append(waiting, id), append(all, id)
	}
	for id, retry := range q.tasks {
		paused := retry.attempts == 0 && !retry.last && !now.Before(retry.until)
		if paused || now.After(retry.until.Add(uploadRetryMemory)) {
			delete(q.tasks, id)
			continue
		}
		if len(all) < maxUploadsExcluded {
			all = append(all, id)
		}
		if now.Before(retry.until) && len(waiting) < maxUploadsExcluded {
			waiting = append(waiting, id)
		}
	}
	return waiting, all
}
