package bootstrap

import (
	"fmt"

	"github.com/EduGoGroup/edugo-worker/internal/flow/review"
	"github.com/EduGoGroup/edugo-worker/internal/llm/api"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// reviewExecutors builds the review flow's executor per mode. In local mode it is the
// lane's generate executor (flows.review.executors, AR-WORKER.5): its provider, its
// host's turn and its model preload. In api mode, the paid provider with its own turn
// and no preload; absent if the API is not configured.
func (b *ResourceBuilder) reviewExecutors() (map[string]review.Executor, error) {
	lane, err := b.Lane("review")
	if err != nil || lane.Generate == nil || lane.Host == nil {
		return nil, fmt.Errorf("review lane executors required before registering review flow")
	}
	out := map[string]review.Executor{
		schoolsettings.ReviewModeLocal: {
			Mode:     schoolsettings.ReviewModeLocal,
			Provider: lane.Generate,
			Cause:    ollama.NewTranslator(hostProbe(lane.Host), lane.Generate),
			Turns:    lane.Host.Turns,
			Preload:  lane.Generate.EnsureLoaded,
		},
	}
	if b.apiProvider != nil {
		out[schoolsettings.ReviewModeAPI] = review.Executor{
			Mode:     schoolsettings.ReviewModeAPI,
			Provider: b.apiProvider,
			Cause:    api.NewTranslator(),
			Turns:    b.apiTurns,
		}
	}
	return out, nil
}

// registerReviewFlow mounts the review flow on the engine (HU-WORKER.2): it replaces the
// review processor and consumes attempt.review_requested.
func (b *ResourceBuilder) registerReviewFlow() error {
	if b.flowEngine == nil {
		return fmt.Errorf("flow engine required before registering review flow")
	}
	executors, err := b.reviewExecutors()
	if err != nil {
		return err
	}
	lock, ok := b.effectivePolicy().Lock("review")
	if !ok {
		return fmt.Errorf("flows.review.lock required before registering review flow")
	}
	f, err := review.New(review.Config{
		Engine:    b.flowEngine,
		Settings:  b.settingsClient,
		Learning:  b.learningClient,
		Reporter:  b.learningRescueClient,
		Executors: executors,
		Lock:      lock,
		Logger:    b.logger,
	})
	if err != nil {
		return fmt.Errorf("building review flow: %w", err)
	}
	b.processorRegistry.Register(f)
	return nil
}
