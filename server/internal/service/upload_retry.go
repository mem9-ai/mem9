package service

import (
	"sync"
	"time"
)

const (
	uploadRetryBase = 30 * time.Second
	uploadRetryMax  = 5 * time.Minute
	// uploadRetryLimit is how long an import may fail on this instance without any
	// progress before it ends.
	uploadRetryLimit = 24 * time.Hour
	// uploadAgeLimit ends imports that fail although restarts keep clearing the
	// memory of this instance. uploadAgeMinAttempts keeps a short outage from ending
	// an old import.
	uploadAgeLimit       = 7 * 24 * time.Hour
	uploadAgeMinAttempts = 10
	// uploadRetryMemory is how long an import that is due may stay unclaimed here
	// before it is forgotten, because another instance finished it.
	uploadRetryMemory = 6 * time.Hour
	// maxUploadsExcluded bounds the exclusion list of one query, far above any
	// expected number of failing imports. Beyond it, failing imports can take slots
	// before new ones again.
	maxUploadsExcluded = 10_000
)

// uploadRetries remembers which imports failed on this instance and when they may
// run again. It is not stored: another instance may have the file or the
// connection this one lacks, and after a restart one early attempt does no harm.
type uploadRetries struct {
	mu    sync.Mutex
	tasks map[string]uploadRetry
}

type uploadRetry struct {
	attempts int
	since    time.Time // first failure without progress since
	done     int       // recorded parts at that time
	until    time.Time
}

// failed records a failed attempt of an import with done recorded parts, and
// reports how often and since when it has failed without progress. Another instance
// may be the one that makes progress. The wait doubles each time up to maxDelay.
func (q *uploadRetries) failed(taskID string, done int, now time.Time, maxDelay time.Duration) (attempts int, since time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	retry := q.tasks[taskID]
	if retry.attempts == 0 || retry.done != done {
		retry = uploadRetry{since: now, done: done}
	}
	retry.attempts++
	retry.until = now.Add(min(uploadRetryBase<<min(retry.attempts-1, 10), maxDelay))
	q.set(taskID, retry)
	return retry.attempts, retry.since
}

// yield lets other imports go first without counting a failure.
func (q *uploadRetries) yield(taskID string, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.set(taskID, uploadRetry{until: now.Add(uploadRetryBase)})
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

// excluded returns the imports that must wait, and all that failed or paused here.
// A claim leaves out all of them first, so that others go before second attempts.
func (q *uploadRetries) excluded(now time.Time) (waiting, all []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for id, retry := range q.tasks {
		if now.After(retry.until.Add(uploadRetryMemory)) {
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
