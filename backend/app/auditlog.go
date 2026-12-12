package app

import (
	"context"
	"time"

	"github.com/automagicops/haliphron/backend/store"
)

// Maintenance of the audit log's month partitions
// (0030_audit_log_partitions.sql, backend/store/auditlog.go).

// auditPartitionsAhead is how many months after the current one are created
// in advance. An audit record is appended inside the transaction it records,
// run admission's among them, so a missing month fails that transaction; two
// months ahead means maintenance would have to fail for a whole month before
// a write ever met a missing partition.
const auditPartitionsAhead = 2

// MinAuditRetention is the shortest audit retention config accepts other than
// zero. The log is the record of what happened to runs that no longer exist,
// and partitions are a month wide: a retention of a day would still keep up to
// a month, and would mostly mean somebody typed the wrong unit.
const MinAuditRetention = 30 * 24 * time.Hour

// AuditMaintenance is what one pass did.
type AuditMaintenance struct {
	Created []string
	Dropped []string
	// Busy are expired partitions whose lock was not granted in time; the
	// next pass tries them again.
	Busy []string
}

// MaintainAuditLog creates the months that will be needed and drops those
// wholly older than the audit retention, none when it is zero. Safe on every
// replica at once: each create and each drop takes one advisory lock and
// rechecks the catalogue.
func (s *Service) MaintainAuditLog(ctx context.Context) (AuditMaintenance, error) {
	var out AuditMaintenance
	created, err := s.store.EnsureAuditPartitions(ctx, auditPartitionsAhead)
	out.Created = created
	if err != nil {
		return out, err
	}
	out.Dropped, out.Busy, err = s.store.DropExpiredAuditPartitions(ctx, s.limits.AuditRetention)
	return out, err
}

// RunAuditMaintenance runs MaintainAuditLog every interval until ctx is done.
func (s *Service) RunAuditMaintenance(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.maintainAuditOnce(ctx)
		}
	}
}

// PrepareAuditLog runs one maintenance pass now, before any listener serves.
// Every mode writes audit records, so every mode runs it once at startup; the
// periodic loop runs where the Cluster API does, which every installation
// has. A failure is logged and not fatal: unless maintenance has been failing
// for months, the current month already exists.
func (s *Service) PrepareAuditLog(ctx context.Context) { s.maintainAuditOnce(ctx) }

func (s *Service) maintainAuditOnce(ctx context.Context) {
	m, err := s.MaintainAuditLog(ctx)
	if len(m.Created) > 0 {
		s.log.Info("audit log partitions created", "partitions", m.Created)
	}
	if len(m.Dropped) > 0 {
		s.log.Info("expired audit log partitions dropped", "partitions", m.Dropped,
			"retention", s.limits.AuditRetention.String())
	}
	if len(m.Busy) > 0 {
		s.log.Warn("expired audit log partitions were busy and are kept until the next pass",
			"partitions", m.Busy)
	}
	if err != nil && !ctxDone(ctx) {
		s.log.Error("audit log maintenance failed", "error", err)
	}
}

// AuditUsage is the audit log's footprint, for the metrics.
func (s *Service) AuditUsage(ctx context.Context) (store.AuditUsage, error) {
	return s.store.AuditUsage(ctx)
}
