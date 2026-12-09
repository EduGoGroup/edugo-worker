package material

import "context"

// parkJob aparca el job en waiting_on="service" con contexto desacoplado tras detener el latido.
func (f *Flow) parkJob(ctx context.Context, jobID string, phase int16, reasonCode string) {}
