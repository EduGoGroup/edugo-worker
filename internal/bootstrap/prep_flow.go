package bootstrap

import (
	"fmt"

	"github.com/EduGoGroup/edugo-worker/internal/flow/prep"
	"github.com/EduGoGroup/edugo-worker/internal/llm/api"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// prepExecutors builds the preparation flow's executor per mode. In local mode it is the
// lane's generate executor (flows.prep.executors, AR-WORKER.5) with the translator of
// its host. In api mode, the paid provider; absent if the API is not configured. The
// preparation takes its turn per call, inside the provider, so no turn is held here.
func (b *ResourceBuilder) prepExecutors() (map[string]prep.Executor, error) {
	lane, err := b.Lane("prep")
	if err != nil || lane.Generate == nil || lane.Host == nil {
		return nil, fmt.Errorf("prep lane executors required before registering prep flow")
	}
	out := map[string]prep.Executor{
		schoolsettings.ReviewModeLocal: {
			Provider: lane.Generate,
			Cause:    ollama.NewTranslator(hostProbe(lane.Host), lane.Generate),
		},
	}
	if b.apiProvider != nil {
		out[schoolsettings.ReviewModeAPI] = prep.Executor{
			Provider: b.apiProvider,
			Cause:    api.NewTranslator(),
		}
	}
	return out, nil
}

// registerPrepFlow mounts the preparation flow on the engine (HU-WORKER.3): it replaces
// the preparation processor and consumes question.prep_requested on its own queue.
func (b *ResourceBuilder) registerPrepFlow() error {
	if b.flowEngine == nil {
		return fmt.Errorf("flow engine required before registering prep flow")
	}
	executors, err := b.prepExecutors()
	if err != nil {
		return err
	}
	f, err := prep.New(prep.Config{
		Engine:    b.flowEngine,
		Settings:  b.settingsClient,
		Learning:  b.learningPrepClient,
		Reporter:  b.learningRescueClient,
		Executors: executors,
		Logger:    b.logger,
	})
	if err != nil {
		return fmt.Errorf("building prep flow: %w", err)
	}
	b.processorRegistry.Register(f)
	return nil
}
