package service

import (
	"sync"
	"time"
)

const (
	uploadRetryBase = 30 * time.Second
	uploadRetryMax  = 5 * time.Minute
	// uploadRetryLimit is how long after its upload an import may keep failing for
	// reasons that can pass. uploadRetryMinAttempts keeps an import that waited that
	// long for its first turn from failing at once.
	uploadRetryLimit       = 24 * time.Hour
	uploadRetryMinAttempts = 3
	// maxUploadsWaiting bounds the exclusion list of one query.
	maxUploadsWaiting = 1000
)

// uploadRetries remembers which imports wait before their next attempt on this
// instance. It is not stored: another instance may have the file or the
// connection this one lacks, and after a restart one early attempt does no harm.
type uploadRetries struct {
	mu    sync.Mutex
	tasks map[string]uploadRetry
}

type uploadRetry struct {
	attempts int
	until    time.Time
}

// failed records a failed attempt and returns how many there were.
func (q *uploadRetries) failed(taskID string, now time.Time) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	attempts := q.tasks[taskID].attempts + 1
	delay := uploadRetryBase << min(attempts-1, 10)
	q.set(taskID, uploadRetry{attempts: attempts, until: now.Add(min(delay, uploadRetryMax))})
	return attempts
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

// waiting returns the imports that must not be claimed yet. It forgets imports
// that nobody claimed here for a while, because another instance finished them.
func (q *uploadRetries) waiting(now time.Time) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	var ids []string
	for id, retry := range q.tasks {
		switch {
		case now.Before(retry.until):
			if len(ids) < maxUploadsWaiting {
				ids = append(ids, id)
			}
		case now.After(retry.until.Add(time.Hour)):
			delete(q.tasks, id)
		}
	}
	return ids
}
