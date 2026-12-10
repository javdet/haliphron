package restapi

import (
	"net/http"
	"time"

	"github.com/automagicops/haliphron/backend/app"
)

type roleStatsEntry struct {
	// Role is null for runs admitted without one.
	Role             *string           `json:"role"`
	Agent            string            `json:"agent"`
	Runs             int64             `json:"runs"`
	Counts           map[string]int64  `json:"counts"`
	Attempts         int64             `json:"attempts"`
	CostUSD          string            `json:"cost_usd"`
	InputTokens      int64             `json:"input_tokens"`
	OutputTokens     int64             `json:"output_tokens"`
	CacheReadTokens  int64             `json:"cache_read_tokens"`
	CacheWriteTokens int64             `json:"cache_write_tokens"`
	Turns            int64             `json:"turns"`
	Duration         quantilesResponse `json:"duration_seconds"`
}

// roleStats sums runs per role and agent. since is optional and RFC 3339.
func (s *Server) roleStats(w http.ResponseWriter, r *http.Request, c caller) {
	var since *time.Time
	if raw := r.URL.Query().Get("since"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			s.fail(w, http.StatusBadRequest, "invalid_request",
				"since must be an RFC 3339 timestamp", "since")
			return
		}
		since = &t
	}
	stats, err := s.app.RoleStats(r.Context(), since, c.Access())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	items := make([]roleStatsEntry, 0, len(stats))
	for _, v := range stats {
		e := roleStatsEntry{
			Agent: v.Agent, Runs: v.Runs, Counts: v.Counts, Attempts: v.Attempts,
			CostUSD: string(v.CostUSD), InputTokens: v.InputTokens, OutputTokens: v.OutputTokens,
			CacheReadTokens: v.CacheReadTokens, CacheWriteTokens: v.CacheWriteTokens, Turns: v.Turns,
			Duration: quantilesResponse{P50: v.Duration.P50, P95: v.Duration.P95},
		}
		if v.Role != "" {
			e.Role = &v.Role
		}
		items = append(items, e)
	}
	s.write(w, http.StatusOK, map[string]any{"since": since, "roles": items})
}

func (s *Server) getAnalyticsSettings(w http.ResponseWriter, r *http.Request, _ caller) {
	settings, err := s.app.AnalyticsSettings(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, analyticsSettingsBody(settings))
}

type analyticsSettingsRequest struct {
	RetentionSeconds *int64 `json:"retention_seconds"`
	MaxBytes         *int64 `json:"max_bytes"`
}

func (s *Server) putAnalyticsSettings(w http.ResponseWriter, r *http.Request, c caller) {
	var req analyticsSettingsRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	for _, f := range []struct {
		name string
		v    *int64
	}{{"retention_seconds", req.RetentionSeconds}, {"max_bytes", req.MaxBytes}} {
		if f.v == nil {
			s.fail(w, http.StatusUnprocessableEntity, "invalid_request", f.name+" is required", f.name)
			return
		}
	}
	settings, err := s.app.PutAnalyticsSettings(r.Context(), *req.RetentionSeconds, *req.MaxBytes, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, analyticsSettingsBody(settings))
}

func analyticsSettingsBody(v app.AnalyticsSettings) map[string]any {
	body := map[string]any{
		"retention_seconds": int64(v.Retention / time.Second),
		"max_bytes":         v.MaxBytes,
		"source":            v.Source,
	}
	if v.UpdatedAt != nil {
		body["updated_by"] = v.UpdatedBy
		body["updated_at"] = v.UpdatedAt
	}
	return body
}
