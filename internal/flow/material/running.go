package material

import "sync"

// Running coordinates active jobs within the same process so a concurrent
// duplicate delivery does not overwrite the in-flight execution.
type Running struct {
	mu     sync.Mutex
	active map[string]struct{}
}

// NewRunning creates an empty registry of in-process active jobs.
func NewRunning() *Running {
	return &Running{active: make(map[string]struct{})}
}

// TryAcquire attempts to claim jobID as active in the current process.
func (r *Running) TryAcquire(jobID string) bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		r.active = make(map[string]struct{})
	}
	if _, exists := r.active[jobID]; exists {
		return false
	}
	r.active[jobID] = struct{}{}
	return true
}

// Release unmarks jobID when execution finishes in the current process.
func (r *Running) Release(jobID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, jobID)
}
