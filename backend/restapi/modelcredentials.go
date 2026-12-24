package restapi

import (
	"net/http"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
)

// The named model keys: GET /model-credentials lists them, PUT and DELETE
// /model-credentials/{name} write them, and /model-credential-defaults/{agent}
// chooses each agent's default. No answer ever carries a value.

type namedModelCredentialRequest struct {
	Type        string            `json:"type,omitempty"`
	Value       string            `json:"value,omitempty"`
	Ref         string            `json:"ref,omitempty"`
	BaseURL     string            `json:"base_url,omitempty"`
	Agents      []runv1.AgentType `json:"agents"`
	Description string            `json:"description,omitempty"`
}

type modelCredentialResponse struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Agents      []string `json:"agents"`
	// DefaultFor are the agents whose runs get this key when their role names
	// none.
	DefaultFor []string `json:"default_for"`
	// Roles are the roles that name this key.
	Roles      []string  `json:"roles"`
	SecretName string    `json:"secret_name"`
	Kind       string    `json:"kind"`
	Type       string    `json:"type,omitempty"`
	Ref        string    `json:"ref,omitempty"`
	BaseURL    string    `json:"base_url,omitempty"`
	Problem    string    `json:"problem,omitempty"`
	CreatedBy  string    `json:"created_by"`
	UpdatedAt  time.Time `json:"updated_at"`
	// Limits is how much of a subscription is used, as the last run with the
	// key saw it. Absent until a run has reported it.
	Limits []modelLimitView `json:"limits,omitempty"`
}

// modelLimitView is one window of a subscription.
type modelLimitView struct {
	Credential       string     `json:"credential,omitempty"`
	Window           string     `json:"window"`
	UsedPercent      int32      `json:"used_percent"`
	RemainingPercent int32      `json:"remaining_percent"`
	ResetsAt         *time.Time `json:"resets_at,omitempty"`
	ObservedAt       time.Time  `json:"observed_at"`
	// Reset is a window that has started again since: the percentages are of
	// the one before.
	Reset bool `json:"reset"`
}

// ModelLimitViews renders limits, each with its key's name when named is set;
// exported for the MCP listener.
func ModelLimitViews(limits []app.ModelLimit, named bool) []modelLimitView {
	out := make([]modelLimitView, 0, len(limits))
	for _, l := range limits {
		v := modelLimitView{Window: l.Window, UsedPercent: l.UsedPercent, RemainingPercent: l.RemainingPercent(),
			ResetsAt: l.ResetsAt, ObservedAt: l.ObservedAt, Reset: l.Reset}
		if named {
			v.Credential = l.Credential
		}
		out = append(out, v)
	}
	return out
}

// modelLimitReadingView is one point of a key's history. What is left and
// whether the window has reset are questions about now, so it has neither.
type modelLimitReadingView struct {
	Window      string     `json:"window"`
	UsedPercent int32      `json:"used_percent"`
	ResetsAt    *time.Time `json:"resets_at,omitempty"`
	ObservedAt  time.Time  `json:"observed_at"`
}

type modelLimitHistoryResponse struct {
	Credential string                  `json:"credential"`
	Since      time.Time               `json:"since"`
	Until      time.Time               `json:"until"`
	Readings   []modelLimitReadingView `json:"readings"`
	// Truncated is a period with more readings than one answer holds: the
	// oldest are missing.
	Truncated bool `json:"truncated"`
}

// defaultLimitPeriod is a request that names no since: the longest window a
// subscription has.
const defaultLimitPeriod = 7 * 24 * time.Hour

// modelLimitHistory is what runs saw of one key's allowance over a period.
func (s *Server) modelLimitHistory(w http.ResponseWriter, r *http.Request, _ caller) {
	until := time.Now().UTC()
	var since time.Time
	for name, at := range map[string]*time.Time{"since": &since, "until": &until} {
		raw := r.URL.Query().Get(name)
		if raw == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			s.fail(w, http.StatusBadRequest, "invalid_request", name+" must be an RFC 3339 timestamp", name)
			return
		}
		*at = t.UTC()
	}
	if since.IsZero() {
		since = until.Add(-defaultLimitPeriod)
	}
	if !since.Before(until) {
		s.fail(w, http.StatusBadRequest, "invalid_request", "since must be before until", "since")
		return
	}
	name := r.PathValue("name")
	readings, truncated, err := s.app.ModelLimitHistory(r.Context(), name, since, until)
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	out := modelLimitHistoryResponse{Credential: name, Since: since, Until: until, Truncated: truncated,
		Readings: make([]modelLimitReadingView, 0, len(readings))}
	for _, l := range readings {
		out.Readings = append(out.Readings, modelLimitReadingView{Window: l.Window, UsedPercent: l.UsedPercent,
			ResetsAt: l.ResetsAt, ObservedAt: l.ObservedAt})
	}
	s.write(w, http.StatusOK, out)
}

type modelCredentialsResponse struct {
	Credentials []modelCredentialResponse `json:"credentials"`
	// Defaults maps each agent that has a default key to the key's name.
	Defaults map[string]string `json:"defaults"`
}

type modelCredentialDefaultRequest struct {
	Credential string `json:"credential"`
}

type modelCredentialInUseBody struct {
	Error      errorDetail `json:"error"`
	Roles      []string    `json:"roles,omitempty"`
	DefaultFor []string    `json:"default_for,omitempty"`
	Runs       int         `json:"runs,omitempty"`
}

func agentNames(agents []runv1.AgentType) []string {
	out := make([]string, 0, len(agents))
	for _, a := range agents {
		out = append(out, string(a))
	}
	return out
}

func modelCredentialView(c app.ModelCredentialInfo) modelCredentialResponse {
	roles := c.Roles
	if roles == nil {
		roles = []string{}
	}
	return modelCredentialResponse{
		Name: c.Name, Description: c.Description,
		Agents: agentNames(c.Agents), DefaultFor: agentNames(c.DefaultFor), Roles: roles,
		SecretName: c.SecretName, Kind: c.Kind, Type: c.Type, Ref: c.RefURI, BaseURL: c.Endpoint,
		Problem: c.Problem, CreatedBy: c.CreatedBy, UpdatedAt: c.UpdatedAt,
	}
}

func (s *Server) listModelCredentials(w http.ResponseWriter, r *http.Request, _ caller) {
	creds, err := s.app.ModelCredentials(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	limits, err := s.app.ModelLimits(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	byName := map[string][]app.ModelLimit{}
	for _, l := range limits {
		byName[l.Credential] = append(byName[l.Credential], l)
	}
	out := modelCredentialsResponse{
		Credentials: make([]modelCredentialResponse, 0, len(creds.Credentials)),
		Defaults:    map[string]string{},
	}
	for _, c := range creds.Credentials {
		view := modelCredentialView(c)
		view.Limits = ModelLimitViews(byName[c.Name], false)
		out.Credentials = append(out.Credentials, view)
	}
	for agent, name := range creds.Defaults {
		out.Defaults[string(agent)] = name
	}
	s.write(w, http.StatusOK, out)
}

func (s *Server) putNamedModelCredential(w http.ResponseWriter, r *http.Request, c caller) {
	var req namedModelCredentialRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	cred, err := s.app.PutNamedModelCredential(r.Context(), r.PathValue("name"), app.NamedModelCredentialRequest{
		Type: req.Type, Value: req.Value, Ref: req.Ref, BaseURL: req.BaseURL,
		Agents: req.Agents, Description: req.Description,
	}, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, modelCredentialView(cred))
}

func (s *Server) deleteModelCredential(w http.ResponseWriter, r *http.Request, _ caller) {
	if err := s.app.DeleteModelCredential(r.Context(), r.PathValue("name")); err != nil {
		s.failFor(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) putModelCredentialDefault(w http.ResponseWriter, r *http.Request, c caller) {
	var req modelCredentialDefaultRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	agent := runv1.AgentType(r.PathValue("agent"))
	if err := s.app.SetDefaultModelCredential(r.Context(), agent, req.Credential, c.Name()); err != nil {
		s.failFor(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteModelCredentialDefault(w http.ResponseWriter, r *http.Request, _ caller) {
	agent := runv1.AgentType(r.PathValue("agent"))
	if err := s.app.UnsetDefaultModelCredential(r.Context(), agent); err != nil {
		s.failFor(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type modelCredentialStatsResponse struct {
	Since       *time.Time                  `json:"since"`
	Credentials []modelCredentialStatsEntry `json:"credentials"`
}

type modelCredentialStatsEntry struct {
	// Credential is null for runs admitted with no key.
	Credential       *string `json:"credential"`
	Runs             int64   `json:"runs"`
	CostUSD          string  `json:"cost_usd"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
}

// modelCredentialStats sums runs and spend per model key. since is optional
// and RFC 3339; without it every run is counted.
func (s *Server) modelCredentialStats(w http.ResponseWriter, r *http.Request, _ caller) {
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
	stats, err := s.app.ModelCredentialStats(r.Context(), since)
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	out := modelCredentialStatsResponse{Since: since, Credentials: make([]modelCredentialStatsEntry, 0, len(stats))}
	for _, m := range stats {
		entry := modelCredentialStatsEntry{
			Runs: m.Runs, CostUSD: string(m.CostUSD),
			InputTokens: m.InputTokens, OutputTokens: m.OutputTokens,
			CacheReadTokens: m.CacheReadTokens, CacheWriteTokens: m.CacheWriteTokens,
		}
		if m.Name != "" {
			name := m.Name
			entry.Credential = &name
		}
		out.Credentials = append(out.Credentials, entry)
	}
	s.write(w, http.StatusOK, out)
}
