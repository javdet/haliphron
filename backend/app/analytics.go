package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Run analytics: the numbers kept about every run after the run itself is
// gone, and the settings that bound them. The store side is
// backend/store/analytics.go.

const (
	// DefaultAnalyticsRetention is how long a run's row is kept until an
	// operator saves another number.
	DefaultAnalyticsRetention = 180 * 24 * time.Hour
	// MinAnalyticsRetention is the shortest that may be saved, zero aside: a
	// week is the smallest piece the table is dropped in.
	MinAnalyticsRetention = 7 * 24 * time.Hour
	// MaxAnalyticsRetention bounds the number so it stays a duration.
	MaxAnalyticsRetention = 10 * 365 * 24 * time.Hour

	// DefaultAnalyticsMaxBytes is the default size limit, 20 GiB.
	DefaultAnalyticsMaxBytes int64 = 20 << 30
	// MinAnalyticsMaxBytes is the smallest limit that may be saved, zero aside.
	MinAnalyticsMaxBytes int64 = 1 << 30
	// MaxAnalyticsMaxBytes is the largest, 100 TiB. It stays exact in the
	// browser's numbers.
	MaxAnalyticsMaxBytes int64 = 100 << 40

	analyticsInterval = time.Minute
	analyticsBatch    = 200
	// meterGrace is how long an ended attempt waits for its report before it
	// is counted without one.
	meterGrace = 10 * time.Minute
)

// Where the settings in force come from.
const (
	AnalyticsDefault  = "default"
	AnalyticsDatabase = "database"
)

// AnalyticsSettings is what is in force.
type AnalyticsSettings struct {
	Retention time.Duration
	MaxBytes  int64
	Source    string
	UpdatedBy string
	UpdatedAt *time.Time
}

// AnalyticsSettings reads the settings in force.
func (s *Service) AnalyticsSettings(ctx context.Context) (AnalyticsSettings, error) {
	stored, err := s.store.AnalyticsSettings(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return AnalyticsSettings{Retention: DefaultAnalyticsRetention,
			MaxBytes: DefaultAnalyticsMaxBytes, Source: AnalyticsDefault}, nil
	}
	if err != nil {
		return AnalyticsSettings{}, err
	}
	return AnalyticsSettings{Retention: stored.Retention, MaxBytes: stored.MaxBytes,
		Source: AnalyticsDatabase, UpdatedBy: stored.UpdatedBy, UpdatedAt: &stored.UpdatedAt}, nil
}

// PutAnalyticsSettings saves both. Zero retention keeps rows forever and zero
// bytes removes the size limit.
func (s *Service) PutAnalyticsSettings(ctx context.Context, retentionSeconds, maxBytes int64,
	by string) (AnalyticsSettings, error) {

	// Compared in seconds, before the conversion: a huge number of seconds
	// would overflow a duration and could land inside the range.
	if retentionSeconds != 0 && (retentionSeconds < int64(MinAnalyticsRetention/time.Second) ||
		retentionSeconds > int64(MaxAnalyticsRetention/time.Second)) {
		return AnalyticsSettings{}, &run.InvalidRequestError{Field: "retention_seconds",
			Detail: fmt.Sprintf("must be between %d (seven days) and %d (ten years), or 0 to keep them forever",
				int64(MinAnalyticsRetention/time.Second), int64(MaxAnalyticsRetention/time.Second))}
	}
	if maxBytes != 0 && (maxBytes < MinAnalyticsMaxBytes || maxBytes > MaxAnalyticsMaxBytes) {
		return AnalyticsSettings{}, &run.InvalidRequestError{Field: "max_bytes",
			Detail: fmt.Sprintf("must be between %d (1 GiB) and %d (100 TiB), or 0 for no limit",
				MinAnalyticsMaxBytes, MaxAnalyticsMaxBytes)}
	}
	if err := s.store.PutAnalyticsSettings(ctx, store.AnalyticsSettings{
		Retention: time.Duration(retentionSeconds) * time.Second, MaxBytes: maxBytes,
	}, by); err != nil {
		return AnalyticsSettings{}, err
	}
	return s.AnalyticsSettings(ctx)
}

// CollectAnalytics copies every ended run that is due and counts every ended
// attempt that is due. The two do not depend on each other: a failure of one
// does not stop the other.
func (s *Service) CollectAnalytics(ctx context.Context) error {
	return errors.Join(s.recordAnalytics(ctx), s.meterAttempts(ctx))
}

func (s *Service) recordAnalytics(ctx context.Context) error {
	settings, err := s.AnalyticsSettings(ctx)
	if err != nil {
		return err
	}
	for !ctxDone(ctx) {
		n, err := s.store.RecordAnalytics(ctx, settings.Retention, analyticsBatch)
		if err != nil || n < analyticsBatch {
			return err
		}
	}
	return ctx.Err()
}

func (s *Service) meterAttempts(ctx context.Context) error {
	for !ctxDone(ctx) {
		n, err := s.store.MeterAttempts(ctx, meterGrace, analyticsBatch)
		if err != nil || n < analyticsBatch {
			return err
		}
	}
	return ctx.Err()
}

// TrimAnalytics drops the weeks past the retention or over the size limit.
func (s *Service) TrimAnalytics(ctx context.Context) ([]string, error) {
	settings, err := s.AnalyticsSettings(ctx)
	if err != nil {
		return nil, err
	}
	return s.store.DropAnalyticsPartitions(ctx, settings.Retention, settings.MaxBytes)
}

// RunAnalytics collects once a minute and trims every trimEvery, the history of
// subscription limits with it, until ctx is done. Every replica may run it.
func (s *Service) RunAnalytics(ctx context.Context, trimEvery time.Duration) {
	if trimEvery <= 0 {
		trimEvery = time.Hour
	}
	collect := time.NewTicker(analyticsInterval)
	defer collect.Stop()
	trim := time.NewTicker(trimEvery)
	defer trim.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-collect.C:
			if err := s.CollectAnalytics(ctx); err != nil && !ctxDone(ctx) {
				s.log.Error("collecting run analytics failed", "error", err)
			}
		case <-trim.C:
			dropped, err := s.TrimAnalytics(ctx)
			if len(dropped) > 0 {
				s.log.Info("old analytics dropped", "partitions", dropped)
			}
			if err != nil && !ctxDone(ctx) {
				s.log.Error("dropping old analytics failed", "error", err)
			}
			if _, err := s.TrimModelLimits(ctx); err != nil && !ctxDone(ctx) {
				s.log.Error("deleting old subscription limits failed", "error", err)
			}
		}
	}
}

// RoleStats is the per-role summary the statistics page shows, for the roles
// the access reaches.
func (s *Service) RoleStats(ctx context.Context, since *time.Time, access Access) ([]store.RoleStats, error) {
	stats, err := s.store.RoleStats(ctx, since)
	if err != nil || !access.Limited() {
		return stats, err
	}
	out := make([]store.RoleStats, 0, len(stats))
	for _, v := range stats {
		if access.AllowsRole(v.Role) {
			out = append(out, v)
		}
	}
	return out, nil
}

// AnalyticsTotals, AnalyticsDurations and AnalyticsUsage are for the metrics.
func (s *Service) AnalyticsTotals(ctx context.Context) ([]store.AnalyticsTotal, error) {
	return s.store.AnalyticsTotals(ctx)
}

// AnalyticsDurations reads the duration histograms.
func (s *Service) AnalyticsDurations(ctx context.Context) ([]store.AnalyticsDuration, error) {
	return s.store.AnalyticsDurations(ctx)
}

// AnalyticsUsage is the disk taken and how far the copying is behind.
func (s *Service) AnalyticsUsage(ctx context.Context) (store.AnalyticsUsage, error) {
	settings, err := s.AnalyticsSettings(ctx)
	if err != nil {
		return store.AnalyticsUsage{}, err
	}
	return s.store.AnalyticsUsage(ctx, settings.Retention)
}
