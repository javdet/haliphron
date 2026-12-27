package mcp

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/restapi"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// The tools.
//
// They are the REST commands under different names, which is the point: a run
// started by an agent and a run started by a person are the same run, admitted
// by the same rules, visible in the same list. Where they differ is who the
// caller is, and that difference is carried by the token rather than by the
// arguments — an agent cannot claim to be a different parent than the one its
// token names.

// tool is one definition as tools/list returns it.
type tool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// Execution is only ever set for a client that negotiated tasks: a field
	// an older client has no definition for is one it may refuse the list over.
	Execution *toolExecution `json:"execution,omitempty"`
}

type toolExecution struct {
	TaskSupport string `json:"taskSupport"`
}

// reposSchema is run_agent's repos argument. An array of objects rather than
// "a string or an object": several MCP clients do not survive oneOf.
var reposSchema = map[string]any{
	"type":     "array",
	"minItems": 1,
	"maxItems": run.MaxReposCeiling,
	"description": "Several repositories instead of repo and base_branch. The first is the working directory; " +
		"the others are cloned beside it under /repos/<name>. The installation limits how many one run may name.",
	"items": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url":         map[string]any{"type": "string", "description": "Clone URL, without credentials."},
			"base_branch": map[string]any{"type": "string", "description": "Default: the remote's default branch (main for the first)."},
			"name":        map[string]any{"type": "string", "description": "Directory under /repos. Not for the first. Default: the URL's last segment."},
			"depth":       map[string]any{"type": "integer", "minimum": 0, "description": "Clone depth, 0 for a full clone. Not for the first. Default: 1."},
		},
		"required": []string{"url"},
	},
}

func toolDefinitions(c Caller, tasks bool) []tool {
	var runAgentExecution *toolExecution
	if tasks {
		// Optional rather than required: run_agent with async and
		// get_run_result is still the whole interface, and a host that does
		// not poll tasks keeps using it.
		runAgentExecution = &toolExecution{TaskSupport: "optional"}
	}
	tools := []tool{
		{
			Name:        "run_agent",
			Title:       "Run an agent",
			Description: "Start one agent run. Returns its run_id immediately, or waits for the result when async is false.",
			Execution:   runAgentExecution,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prompt":          map[string]any{"type": "string", "description": "What the agent should do."},
					"agent":           map[string]any{"type": "string", "enum": runv1.AgentTypes},
					"model":           map[string]any{"type": "string"},
					"role":            map[string]any{"type": "string", "description": "A configured role: its tools, model and files."},
					"repo":            map[string]any{"type": "string", "description": "Clone URL. Omit for a run without a repository."},
					"base_branch":     map[string]any{"type": "string"},
					"repos":           reposSchema,
					"timeout_seconds": map[string]any{"type": "integer", "minimum": 60, "maximum": 86400},
					"max_cost_usd":    map[string]any{"type": "string", "description": "Ceiling for this run, as a decimal."},
					"async":           map[string]any{"type": "boolean", "description": "Default true. False waits for the run to finish."},
					"wait_seconds":    map[string]any{"type": "integer", "description": "How long to wait when async is false."},
					"session":         sessionSchema,
				},
				"required": []string{"prompt"},
			},
		},
		{
			Name:        "get_run_result",
			Title:       "Read a run",
			Description: "The state of a run, the latest progress line it reported, and its result when it has one.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id": map[string]any{"type": "string"},
					"wait_seconds": map[string]any{
						"type":        "integer",
						"description": "Wait this long for the run to finish before answering.",
					},
				},
				"required": []string{"run_id"},
			},
		},
		{
			Name:        "cancel_run",
			Title:       "Cancel a run",
			Description: "Ask a run to stop. Delivery is asynchronous: the instruction reaches the cluster on its next heartbeat.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id": map[string]any{"type": "string"},
					"reason": map[string]any{"type": "string"},
				},
				"required": []string{"run_id"},
			},
		},
		{
			Name:  "cancel_run_tree",
			Title: "Cancel a run and everything it started",
			Description: "Stop a run, every run it started, every run those started, and the work any of them deferred. " +
				"Works after the run itself has ended. None of them can start another run afterwards. " +
				"Delivery is asynchronous, as with cancel_run.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id": map[string]any{"type": "string"},
					"reason": map[string]any{"type": "string"},
				},
				"required": []string{"run_id"},
			},
		},
		{
			Name:        "list_runs",
			Title:       "List runs",
			Description: "Recent runs, most recent first.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"role":   map[string]any{"type": "string"},
					"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
				},
			},
		},
		{
			Name:        "list_roles",
			Title:       "List roles",
			Description: "The roles a run may be started under, each with a description of what it is for. Pass the chosen name as run_agent's role.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}

	if c.Parent != nil {
		// An agent sees what it may do to its own children, its own locks and
		// its own notes, and nothing about the platform's configuration.
		// list_clusters exists for an operator without a UI, not for a pod.
		tools = append(tools, lockToolDefinitions(c)...)
		return append(tools, noteToolDefinitions(c)...)
	}
	if c.Token.Allows(store.ScopeRunsRead) {
		// An operator may look at the locks; holding one takes a run.
		tools = append(tools, lockToolDefinitions(c)...)
	}
	tools = append(tools, limitsToolDefinitions(c)...)
	// Configuring roles is for an operator's own agent connecting from
	// outside, never for an agent this platform started: see roles.go.
	tools = append(tools, roleToolDefinitions(c)...)
	// Schedules likewise: see schedules.go.
	tools = append(tools, scheduleToolDefinitions(c)...)
	// Sessions are a person's: see sessions.go.
	tools = append(tools, sessionToolDefinitions(c)...)
	return append(tools, tool{
		Name:        "list_clusters",
		Title:       "List clusters",
		Description: "The clusters registered with this control plane and their capacity.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	})
}

// callParams is the tools/call envelope.
type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	// Task is the task augmentation, {"ttl": ...}. Its presence is what makes
	// a call a task; its ttl is a request the server answers with its own.
	Task json.RawMessage `json:"task,omitempty"`
}

// toolResult is what a tool returns. The structured content is the answer;
// the text block beside it is the same thing rendered, because a model reads
// the text and a program reads the structure, and giving only one of them
// forces the other to guess.
type toolResult struct {
	Content           []contentBlock `json:"content"`
	StructuredContent any            `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError,omitempty"`
	Meta              map[string]any `json:"_meta,omitempty"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (s *Server) call(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	var params callParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "params must hold name and arguments"}
	}
	args := params.Arguments
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}

	// A task augmentation from a client that did not negotiate tasks is
	// ignored, as the specification requires of a server that has not
	// declared them to it: the call is served as the plain call it would have
	// been before tasks existed.
	if speaksTasks(r) && len(params.Task) > 0 && string(params.Task) != "null" {
		if params.Name != "run_agent" {
			return nil, &rpcError{Code: codeMethodNotFound,
				Message: "tool " + params.Name + " cannot be called as a task"}
		}
		return s.runAgentTask(r, c, args)
	}

	switch params.Name {
	case "run_agent":
		return s.runAgent(r, c, args)
	case "get_run_result":
		return s.getRunResult(r, c, args)
	case "cancel_run":
		return s.cancelRun(r, c, args)
	case "cancel_run_tree":
		return s.cancelRunTree(r, c, args)
	case "list_runs":
		return s.listRuns(r, c, args)
	case "list_roles":
		return s.listRoles(r, c)
	case "get_role":
		return s.getRole(r, c, args)
	case "put_role":
		return s.putRole(r, c, args)
	case "delete_role":
		return s.deleteRole(r, c, args)
	case "inspect_marketplace":
		return s.inspectMarketplace(r, c, args)
	case "list_schedules":
		return s.listSchedules(r, c)
	case "put_schedule":
		return s.putSchedule(r, c, args)
	case "delete_schedule":
		return s.deleteSchedule(r, c, args)
	case "run_schedule":
		return s.runSchedule(r, c, args)
	case "set_lock":
		return s.setLock(r, c, args)
	case "unset_lock":
		return s.unsetLock(r, c, args)
	case "list_locks":
		return s.listLocks(r, c)
	case "schedule_agent":
		return s.scheduleAgent(r, c, args)
	case "put_note":
		return s.putNote(r, c, args)
	case "get_note":
		return s.getNote(r, c, args)
	case "list_notes":
		return s.listNotes(r, c, args)
	case "delete_note":
		return s.deleteNote(r, c, args)
	case "report_progress":
		return s.reportProgress(r, c, args)
	case "get_usage_limits":
		return s.usageLimits(r, c)
	case "send_message":
		return s.sendMessage(r, c, args)
	case "get_messages":
		return s.getMessages(r, c, args)
	case "close_session":
		return s.closeSession(r, c, args)
	case "list_clusters":
		if c.Parent != nil {
			return failed("an agent's token does not carry the platform's configuration"), nil
		}
		return s.listClusters(r)
	default:
		return nil, &rpcError{Code: codeMethodNotFound, Message: "no tool " + params.Name}
	}
}

type runAgentArgs struct {
	Prompt string `json:"prompt"`

	Agent string `json:"agent,omitempty"`
	Model string `json:"model,omitempty"`
	Role  string `json:"role,omitempty"`

	Repo       string    `json:"repo,omitempty"`
	BaseBranch string    `json:"base_branch,omitempty"`
	Repos      []repoArg `json:"repos,omitempty"`

	TimeoutSeconds int32  `json:"timeout_seconds,omitempty"`
	MaxCostUSD     string `json:"max_cost_usd,omitempty"`
	Priority       int32  `json:"priority,omitempty"`

	Async       *bool `json:"async,omitempty"`
	WaitSeconds int32 `json:"wait_seconds,omitempty"`

	// Session narrows the role's session: false, or bounds below the role's.
	Session *restapi.SessionField `json:"session,omitempty"`

	// IdempotencyKey lets a caller that retries on a timeout get the first run
	// back instead of a second one. Named in the arguments rather than taken
	// from a header because an MCP client has no headers to speak of.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// repoArg is one entry of run_agent's repos.
type repoArg struct {
	URL        string `json:"url"`
	BaseBranch string `json:"base_branch,omitempty"`
	Name       string `json:"name,omitempty"`
	Depth      *int32 `json:"depth,omitempty"`
}

func (s *Server) runAgent(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	args, opts, submitted, err := s.admit(r, c, raw)
	if err != nil {
		var rpcErr *rpcError
		if errorsAs(err, &rpcErr) {
			return nil, rpcErr
		}
		var no refusal
		if errorsAs(err, &no) {
			return failed(string(no)), nil
		}
		return toolError(err), nil
	}

	result := submitted.Run
	if args.Async != nil && !*args.Async {
		waited, err := s.app.WaitForResult(r.Context(), result.ID,
			time.Duration(args.WaitSeconds)*time.Second)
		if err != nil {
			return toolError(err), nil
		}
		result = waited
	}

	view := restapi.RunView(result)
	s.recordSubmission(r, opts, submitted, view)
	return ok(fmt.Sprintf("run %s is %s", result.ID, result.ReportedStatus()), view), nil
}

// refusal is a run_agent call that admitted nothing, for a reason the caller
// can act on.
type refusal string

func (e refusal) Error() string { return string(e) }

// admit is run_agent's admission, shared by the plain call and the task so
// that the two cannot admit a run by different rules. What it refuses with is
// an *rpcError, a refusal, or an error from the use case; each caller renders
// them the way its own answer has room for.
func (s *Server) admit(r *http.Request, c Caller, raw json.RawMessage) (runAgentArgs, app.SubmitOptions, app.Submitted, error) {
	var args runAgentArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return args, app.SubmitOptions{}, app.Submitted{},
			&rpcError{Code: codeInvalidParams, Message: "arguments could not be read"}
	}
	if !c.Token.Allows(store.ScopeRunsWrite) {
		return args, app.SubmitOptions{}, app.Submitted{}, refusal("this token cannot start runs")
	}

	submit := run.SubmitRequest{
		Prompt:         args.Prompt,
		Agent:          runv1.AgentType(args.Agent),
		Model:          args.Model,
		Role:           args.Role,
		RepoURL:        args.Repo,
		BaseBranch:     args.BaseBranch,
		TimeoutSeconds: args.TimeoutSeconds,
		MaxCostUSD:     runv1.MoneyUSD(args.MaxCostUSD),
		Priority:       args.Priority,
		Session:        args.Session.Request(),
		CreatedBy:      c.Name(),
		CreatedVia:     c.Via(),
		AllowedRoles:   c.Access().Roles,
	}
	if len(args.Repos) > 0 {
		repos := make([]run.RepoRequest, len(args.Repos))
		for i, a := range args.Repos {
			repos[i] = run.RepoRequest{URL: a.URL, BaseBranch: a.BaseBranch, Name: a.Name, Depth: a.Depth}
		}
		if err := submit.SetRepos(repos); err != nil {
			return args, app.SubmitOptions{}, app.Submitted{}, err
		}
	}
	if c.Parent != nil {
		submit.ParentRunID = c.Parent.ID
		submit.Depth = c.Parent.Depth + 1
		if submit.Role == "" {
			submit.Role = c.Parent.Role
		}
		if submit.RepoURL == "" {
			submit.RepoURL = c.Parent.RepoURL
		}
		if submit.MaxCostUSD == "" {
			// A child inherits its parent's ceiling rather than the
			// installation's: an agent that can start children with a fresh
			// budget each is an agent with no budget at all.
			submit.MaxCostUSD = c.Parent.MaxCostUSD
		}
	}

	opts := app.SubmitOptions{Scope: "mcp.run_agent"}
	if args.IdempotencyKey != "" {
		opts.Key = args.IdempotencyKey
		opts.Body = raw
	}

	submitted, err := s.app.Submit(r.Context(), submit, opts)
	if err != nil {
		return args, opts, app.Submitted{}, err
	}
	return args, opts, submitted, nil
}

// recordSubmission records what a first admission answered, so that a retry
// under the same idempotency key is given the same run.
func (s *Server) recordSubmission(r *http.Request, opts app.SubmitOptions, submitted app.Submitted, view any) {
	if submitted.Replayed {
		return
	}
	body, err := json.Marshal(view)
	if err != nil {
		return
	}
	if err := s.app.CompleteSubmission(r.Context(), opts, submitted.Run.ID, 200, body); err != nil {
		s.log.Error("could not record an idempotent answer", "run", submitted.Run.ID, "error", err)
	}
}

type runIDArgs struct {
	RunID       string `json:"run_id"`
	WaitSeconds int32  `json:"wait_seconds,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

func (s *Server) getRunResult(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	var args runIDArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "arguments could not be read"}
	}
	id := runv1.ULID(args.RunID)
	if !run.ValidULID(id) {
		return failed("run_id is not an identifier this system issues"), nil
	}

	if !c.mayRead() {
		return failed(outOfReach), nil
	}
	item, err := s.app.Run(r.Context(), id, c.Access())
	if err != nil {
		return c.runError(err), nil
	}

	if args.WaitSeconds > 0 {
		waited, err := s.app.WaitForResult(r.Context(), id, time.Duration(args.WaitSeconds)*time.Second)
		if err != nil {
			return toolError(err), nil
		}
		item = waited
	}

	return ok(runText(item), restapi.RunView(item)), nil
}

// runText is a run rendered for a model: its status, and its summary when it
// has one. A pull request the agent opened is in the summary, in its words.
func runText(item store.Run) string {
	text := fmt.Sprintf("run %s is %s", item.ID, item.ReportedStatus())
	for _, next := range item.ContinuedBy {
		// Its status is about its own exit: without this line a reader takes
		// Succeeded for the end of the work.
		if next.RunID != "" {
			text += fmt.Sprintf("\nIt handed the rest of its task to run %s.", next.RunID)
		} else {
			text += fmt.Sprintf("\nIt handed the rest of its task to a later run, which has not started yet (deferred run %s).",
				next.DeferredID)
		}
	}
	if progress := progressText(item); progress != "" {
		text += "\n" + progress
	}
	if item.ResultSummary != "" {
		text += "\n\n" + item.ResultSummary
	}
	return text
}

func (s *Server) cancelRun(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	var args runIDArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "arguments could not be read"}
	}
	if !c.Token.Allows(store.ScopeRunsWrite) {
		return failed("this token cannot cancel runs"), nil
	}
	id := runv1.ULID(args.RunID)
	if !run.ValidULID(id) {
		return failed("run_id is not an identifier this system issues"), nil
	}

	if !c.mayRead() {
		return failed(outOfReach), nil
	}
	cancelled, err := s.app.Cancel(r.Context(), id, c.Parent, c.Name(), args.Reason, c.Access())
	if err != nil {
		return c.runError(err), nil
	}
	return ok(fmt.Sprintf("cancellation requested for %s", id), restapi.RunView(cancelled)), nil
}

// cancelRunTree leaves the question of which trees an agent may cancel to app:
// it is any run below its own, at any depth, which is wider than what it reads.
func (s *Server) cancelRunTree(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	var args runIDArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "arguments could not be read"}
	}
	if !c.Token.Allows(store.ScopeRunsWrite) {
		return failed("this token cannot cancel runs"), nil
	}
	id := runv1.ULID(args.RunID)
	if !run.ValidULID(id) {
		return failed("run_id is not an identifier this system issues"), nil
	}

	tree, err := s.app.CancelTree(r.Context(), id, c.Parent, c.Name(), c.Via(), args.Reason, c.Access())
	if errorsIs(err, app.ErrTreeNotYours) {
		return failed(outOfReach), nil
	}
	if err != nil {
		return toolError(err), nil
	}

	text := fmt.Sprintf("cancellation requested for the tree of %s: %d run(s) and %d deferred run(s)",
		id, len(tree.Runs), len(tree.Deferred))
	for _, m := range tree.Runs {
		text += fmt.Sprintf("\n%s  %s", m.ID, m.Status)
	}
	if tree.Partial {
		text += "\nPart of the tree is outside this token's roles and was not cancelled."
	}
	return ok(text, restapi.TreeView(id, tree)), nil
}

type listRunsArgs struct {
	Status []string `json:"status,omitempty"`
	Role   string   `json:"role,omitempty"`
	Limit  int      `json:"limit,omitempty"`
}

func (s *Server) listRuns(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	var args listRunsArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "arguments could not be read"}
	}

	filter := store.RunFilter{Status: args.Status, Role: args.Role, Limit: args.Limit}

	runs, err := s.app.Runs(r.Context(), filter, c.Access())
	if err != nil {
		return toolError(err), nil
	}

	views := make([]any, 0, len(runs))
	lines := make([]string, 0, len(runs))
	for _, item := range runs {
		views = append(views, restapi.RunView(item))
		lines = append(lines, fmt.Sprintf("%s  %-12s %s", item.ID, item.ReportedStatus(), item.Model))
	}
	return ok(joinLines(lines), map[string]any{"runs": views}), nil
}

func (s *Server) listRoles(r *http.Request, c Caller) (any, *rpcError) {
	// The roles the caller's limit reaches, an agent's included: a child it
	// could not be admitted under is not a choice worth offering it.
	roles, err := s.app.Roles(r.Context(), c.Access())
	if err != nil {
		return toolError(err), nil
	}
	// The name and what the role is for, and nothing of how it is configured.
	// The caller is choosing a role, not auditing one, and the spec holds what
	// an agent has no business reading: the system prompt, env values, MCP
	// server addresses.
	lines := make([]string, 0, len(roles))
	items := make([]any, 0, len(roles))
	for _, role := range roles {
		description := app.RoleDescription(role)
		line := role.Name
		if description != "" {
			line += " — " + description
		}
		lines = append(lines, line)
		items = append(items, map[string]any{"name": role.Name, "description": description})
	}
	return ok(joinLines(lines), map[string]any{"roles": items}), nil
}

func (s *Server) listClusters(r *http.Request) (any, *rpcError) {
	clusters, err := s.app.Store().ListClusters(r.Context())
	if err != nil {
		return toolError(err), nil
	}
	lines := make([]string, 0, len(clusters))
	items := make([]any, 0, len(clusters))
	for _, c := range clusters {
		line := fmt.Sprintf("%s  %-12s %d/%d slots", c.Name, c.Status, c.FreeSlots, c.CapacitySlots)
		if len(c.Environments) > 0 {
			line += "  environments: " + strings.Join(c.Environments, ", ")
		}
		lines = append(lines, line)
		envs := c.Environments
		if envs == nil {
			envs = []string{}
		}
		items = append(items, map[string]any{
			"cluster_id": string(c.ID), "name": c.Name, "status": c.Status,
			"free_slots": c.FreeSlots, "capacity_slots": c.CapacitySlots, "environments": envs,
			"quota_exhausted": c.QuotaExhausted, "last_heartbeat_at": c.LastHeartbeatAt,
		})
	}
	return ok(joinLines(lines), map[string]any{"clusters": items}), nil
}

// outOfReach answers for a run an agent may not read and for one that does not
// exist alike.
const outOfReach = "this token does not reach that run"

// mayRead reports whether the caller may read runs at all. Which runs is
// app.Access's: a per-run token's own, the ones it started, and the ones it was
// started to continue after.
func (c Caller) mayRead() bool { return c.Parent != nil || c.Token.Allows(store.ScopeRunsRead) }

// runError renders a failure to reach the run a call named.
func (c Caller) runError(err error) toolResult {
	if errorsIs(err, app.ErrRunNotYours) || (c.Parent != nil && errorsIs(err, store.ErrNotFound)) {
		return failed(outOfReach)
	}
	return toolError(err)
}

// ok is a successful tool result: text for the model, structure for a program.
func ok(text string, structured any) toolResult {
	return toolResult{
		Content:           []contentBlock{{Type: "text", Text: text}},
		StructuredContent: structured,
	}
}

// failed is a tool-level failure. It is a result rather than a JSON-RPC error
// on purpose: the protocol reserves errors for the call not happening, while a
// refusal the model can act on — a bad argument, a run it cannot reach — is
// something it should see and respond to.
func failed(text string) toolResult {
	return toolResult{Content: []contentBlock{{Type: "text", Text: text}}, IsError: true}
}

func toolError(err error) toolResult {
	var invalid *run.InvalidRequestError
	if errorsAs(err, &invalid) {
		return failed(invalid.Field + ": " + invalid.Detail)
	}
	var notAllowed *app.RoleNotPermittedError
	if errorsAs(err, &notAllowed) {
		return failed(notAllowed.Error())
	}
	var notStartable *app.NotStartableError
	if errorsAs(err, &notStartable) {
		return failed(notStartable.Error())
	}
	if errorsIs(err, store.ErrNotFound) {
		return failed("no such run")
	}
	if errorsIs(err, store.ErrRunTerminal) {
		return failed("that run has already ended")
	}
	var limit *store.SessionLimitError
	if errorsAs(err, &limit) {
		return failed(fmt.Sprintf("%d sessions are open, the installation's limit; close one, or start this run with session false",
			limit.Limit))
	}
	return failed("the request could not be completed")
}

func joinLines(lines []string) string {
	if len(lines) == 0 {
		return "(none)"
	}
	out := lines[0]
	for _, line := range lines[1:] {
		out += "\n" + line
	}
	return out
}

// errorsIs and errorsAs are the standard helpers, named locally so that the
// file reads without a package qualifier on every line of toolError.
func errorsIs(err, target error) bool { return stderrors.Is(err, target) }

func errorsAs(err error, target any) bool { return stderrors.As(err, target) }
