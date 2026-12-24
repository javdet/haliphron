package app

import (
	"context"
	"slices"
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

// ModelLimitRetention is how long readings are kept: long enough to compare
// months, and short enough that the table never matters. A key has one row per
// window for each turn of a run.
const ModelLimitRetention = 90 * 24 * time.Hour

// MaxModelLimitReadings bounds one read of the history.
const MaxModelLimitReadings = 10000

// ModelLimitHistory returns a key's readings seen in [since, until), oldest
// first. When there are more than MaxModelLimitReadings the oldest are left out
// and truncated is set. store.ErrNotFound is a key that does not exist.
func (s *Service) ModelLimitHistory(ctx context.Context, credential string, since, until time.Time) (
	readings []store.ModelCredentialLimit, truncated bool, err error) {

	if _, err := s.store.ModelCredentialByName(ctx, credential); err != nil {
		return nil, false, err
	}
	readings, err = s.store.ModelCredentialLimitReadings(ctx, credential, since, until, MaxModelLimitReadings+1)
	if err != nil {
		return nil, false, err
	}
	if truncated = len(readings) > MaxModelLimitReadings; truncated {
		readings = readings[:MaxModelLimitReadings]
	}
	slices.Reverse(readings)
	return readings, truncated, nil
}

// TrimModelLimits deletes the readings past ModelLimitRetention.
func (s *Service) TrimModelLimits(ctx context.Context) (int64, error) {
	return s.store.DeleteModelCredentialLimitReadings(ctx, s.now().Add(-ModelLimitRetention))
}

// ModelLimits returns the latest reading of every window of every key a run has
// reported.
func (s *Service) ModelLimits(ctx context.Context) ([]ModelLimit, error) {
	stored, err := s.store.ModelCredentialLimits(ctx)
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
