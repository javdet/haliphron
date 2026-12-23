package app

import (
	"context"
	"time"

	"github.com/automagicops/haliphron/backend/store"
)

// How much of a model subscription is left, as the last run with the key saw
// it. The number is the provider's, passed on by the agent CLI; nothing here
// asks the provider, so between runs it stands still while the subscription
// may be used elsewhere. Every view says when it was seen.

// ModelLimit is one window of one key.
type ModelLimit struct {
	store.ModelCredentialLimit
	// Reset is a window that has started again since it was seen: the
	// percentage is history, and how much is used now is not known until the
	// next run.
	Reset bool
}

// RemainingPercent is what was left of the window.
func (l ModelLimit) RemainingPercent() int32 { return max(100-l.UsedPercent, 0) }

// ModelLimits returns the windows of every key a run has reported, or of one
// key when credential is not empty.
func (s *Service) ModelLimits(ctx context.Context, credential string) ([]ModelLimit, error) {
	stored, err := s.store.ModelCredentialLimits(ctx, credential)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]ModelLimit, 0, len(stored))
	for _, l := range stored {
		out = append(out, ModelLimit{ModelCredentialLimit: l, Reset: l.ResetsAt != nil && !l.ResetsAt.After(now)})
	}
	return out, nil
}
