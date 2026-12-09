package material

// Running coordina los jobs activos dentro del mismo proceso para evitar que
// una segunda entrega concurrente del mismo job pise a la primera.
type Running struct{}

// NewRunning construye un registro vacío de jobs activos en el proceso.
func NewRunning() *Running {
	return &Running{}
}

// TryAcquire intenta reservar jobID como activo en el proceso actual.
func (r *Running) TryAcquire(jobID string) bool {
	return false
}

// Release libera jobID al finalizar la ejecución en el proceso actual.
func (r *Running) Release(jobID string) {}
