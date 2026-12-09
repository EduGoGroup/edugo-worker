package material

import "sync"

// Running coordina los jobs activos dentro del mismo proceso para evitar que
// una segunda entrega concurrente del mismo job pise a la primera.
type Running struct {
	mu     sync.Mutex
	active map[string]struct{}
}

// NewRunning construye un registro vacío de jobs activos en el proceso.
func NewRunning() *Running {
	return &Running{active: make(map[string]struct{})}
}

// TryAcquire intenta reservar jobID como activo en el proceso actual.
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

// Release libera jobID al finalizar la ejecución en el proceso actual.
func (r *Running) Release(jobID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, jobID)
}
