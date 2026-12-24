package entrypoint

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// MCP for a CLI that expands nothing in its configuration.
//
// claude-code, codex and opencode each let the file name a variable, so that a
// credential is never written to it. agy does not, so the file names a loopback
// address instead and this process adds the headers on the way through. A stdio
// server is started through `haliphron-entrypoint mcp-exec`, which expands the
// references and becomes the server.

// mcpProxy forwards /mcp/<server> on a loopback port to that server.
type mcpProxy struct {
	base   string
	server *http.Server
	logf   func(string, ...any)

	mu      sync.RWMutex
	targets map[string]mcpTarget
}

type mcpTarget struct {
	url     *url.URL
	headers map[string]string
}

const mcpProxyPath = "/mcp/"

func startMCPProxy(logf func(string, ...any)) (*mcpProxy, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &mcpProxy{base: "http://" + listener.Addr().String(), logf: logf, targets: map[string]mcpTarget{}}
	p.server = &http.Server{Handler: p, ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = p.server.Serve(listener) }()
	return p, nil
}

func (p *mcpProxy) close() {
	if p != nil {
		_ = p.server.Close()
	}
}

// add registers a server and returns the address the CLI is given.
func (p *mcpProxy) add(name, target string, headers map[string]string) (string, error) {
	parsed, err := url.Parse(target)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		// The URL is not repeated: it can carry a credential.
		return "", errors.New("its url is not an http or https URL")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.targets[name] = mcpTarget{url: parsed, headers: headers}
	return p.address(name), nil
}

func (p *mcpProxy) address(name string) string { return p.base + mcpProxyPath + url.PathEscape(name) }

func (p *mcpProxy) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	name, found := strings.CutPrefix(req.URL.Path, mcpProxyPath)
	p.mu.RLock()
	target, known := p.targets[name]
	p.mu.RUnlock()
	if !found || !known {
		http.NotFound(w, req)
		return
	}
	proxy := httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := *target.url
			if pr.In.URL.RawQuery != "" && out.RawQuery != "" {
				out.RawQuery += "&" + pr.In.URL.RawQuery
			} else if pr.In.URL.RawQuery != "" {
				out.RawQuery = pr.In.URL.RawQuery
			}
			pr.Out.URL = &out
			pr.Out.Host = out.Host
			for header, value := range target.headers {
				if http.CanonicalHeaderKey(header) == "Host" {
					pr.Out.Host = value
					continue
				}
				pr.Out.Header.Set(header, value)
			}
		},
		// An answer can be a stream that lasts as long as the tool call.
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			if req.Context().Err() == nil {
				p.logf("mcp: the server %s could not be reached: %v", name, err)
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, req)
}

// ---------------------------------------------------------------------------
// Variables

// varPattern is claude-code's ${NAME} and ${NAME:-default}.
var varPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-[^}]*)?\}`)

// expandVars substitutes what is set, takes the default of what is not, and
// leaves the rest as written, which is what claude-code does.
func expandVars(s string, lookup func(string) (string, bool)) string {
	return varPattern.ReplaceAllStringFunc(s, func(ref string) string {
		m := varPattern.FindStringSubmatch(ref)
		if value, ok := lookup(m[1]); ok && (value != "" || m[2] == "") {
			return value
		}
		if m[2] != "" {
			return strings.TrimPrefix(m[2], ":-")
		}
		return ref
	})
}

// lookupIn reads an environment in os.Environ's form. The last of two wins, as
// it does in a child process.
func lookupIn(env []string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		for i := len(env) - 1; i >= 0; i-- {
			if key, value, _ := strings.Cut(env[i], "="); key == name {
				return value, true
			}
		}
		return "", false
	}
}

// ---------------------------------------------------------------------------
// mcp-exec

// The entrypoint's subcommands: what an agent CLI is configured to run.
const (
	SubcommandAgyHook = "agy-hook"
	SubcommandMCPExec = "mcp-exec"
)

// mcpExecCommand is how the CLI starts a stdio server: through this binary,
// with the references still in place. Only a variable that holds a reference
// goes on the command line; a literal stays in env, out of /proc.
func mcpExecCommand(s claudeMCPServer) (command string, args []string, env map[string]string, err error) {
	self, err := os.Executable()
	if err != nil {
		return "", nil, nil, err
	}
	args = []string{SubcommandMCPExec}
	env = map[string]string{}
	names := make([]string, 0, len(s.Env))
	for name := range s.Env {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if varPattern.MatchString(s.Env[name]) {
			args = append(args, name+"="+s.Env[name])
			continue
		}
		env[name] = s.Env[name]
	}
	args = append(append(args, "--", s.Command), s.Args...)
	return self, args, env, nil
}

// MCPExec is `haliphron-entrypoint mcp-exec [NAME=VALUE]... -- command [arg]...`:
// it expands ${NAME} in all of them from its own environment and becomes the
// command. It returns only when it could not.
func MCPExec(args []string, stderr io.Writer) int {
	path, argv, env, err := mcpExecTarget(args, os.Environ())
	if err == nil {
		err = syscall.Exec(path, argv, env)
	}
	fmt.Fprintf(stderr, "haliphron %s: %v\n", SubcommandMCPExec, err)
	return 127
}

func mcpExecTarget(args, environ []string) (path string, argv, env []string, err error) {
	split := slices.Index(args, "--")
	if split < 0 || split+1 >= len(args) {
		return "", nil, nil, errors.New("no command given")
	}
	lookup := lookupIn(environ)
	env = slices.Clone(environ)
	for _, pair := range args[:split] {
		name, value, _ := strings.Cut(pair, "=")
		env = slices.DeleteFunc(env, func(e string) bool { return strings.HasPrefix(e, name+"=") })
		env = append(env, name+"="+expandVars(value, lookup))
	}
	for _, arg := range args[split+1:] {
		argv = append(argv, expandVars(arg, lookup))
	}
	if path, err = exec.LookPath(argv[0]); err != nil {
		return "", nil, nil, err
	}
	return path, argv, env, nil
}

// ---------------------------------------------------------------------------
// Asking a server whether it is there

const (
	// mcpProbeTimeout leaves room for npx to download a server.
	mcpProbeTimeout = 90 * time.Second
	mcpProtocol     = "2025-06-18"
	maxMCPMessage   = 16 << 20
)

// probeMCPServers starts a session with every server, lists its tools, and
// names those that did not answer.
func (r *Run) probeMCPServers(servers map[string]claudeMCPServer) func(context.Context) []string {
	return func(ctx context.Context) []string {
		ctx, cancel := context.WithTimeout(ctx, mcpProbeTimeout)
		defer cancel()
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			down []string
		)
		for name, server := range servers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var tools int
				var err error
				if server.URL != "" || server.Type == "http" {
					tools, err = probeHTTP(ctx, r.mcpProxy.address(name))
				} else {
					tools, err = r.probeStdio(ctx, server)
				}
				if err == nil {
					r.logf("mcp check: %s answers with %d tool(s)", name, tools)
					return
				}
				r.logf("mcp check: %s does not answer: %v", name, err)
				mu.Lock()
				down = append(down, name)
				mu.Unlock()
			}()
		}
		wg.Wait()
		slices.Sort(down)
		return down
	}
}

type mcpMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int            `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func mcpRequest(id int, method string, params any) mcpMessage {
	return mcpMessage{JSONRPC: "2.0", ID: &id, Method: method, Params: params}
}

// mcpHandshake runs the three messages of a check over a transport.
func mcpHandshake(call func(mcpMessage) (json.RawMessage, error)) (int, error) {
	if _, err := call(mcpRequest(1, "initialize", map[string]any{
		"protocolVersion": mcpProtocol,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "haliphron", "version": "1"},
	})); err != nil {
		return 0, fmt.Errorf("initialize: %w", err)
	}
	if _, err := call(mcpMessage{JSONRPC: "2.0", Method: "notifications/initialized"}); err != nil {
		return 0, fmt.Errorf("notifications/initialized: %w", err)
	}
	raw, err := call(mcpRequest(2, "tools/list", map[string]any{}))
	if err != nil {
		return 0, fmt.Errorf("tools/list: %w", err)
	}
	var list struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return 0, fmt.Errorf("tools/list: %w", err)
	}
	return len(list.Tools), nil
}

// answerTo reports whether a message is the answer to a request, and what it
// says. Anything else a server sends meanwhile is not.
func (m mcpMessage) answerTo(req mcpMessage) (json.RawMessage, bool, error) {
	if m.ID == nil || *m.ID != *req.ID || m.Method != "" {
		return nil, false, nil
	}
	if m.Error != nil {
		return nil, true, fmt.Errorf("the server answered with error %d: %s", m.Error.Code, m.Error.Message)
	}
	return m.Result, true, nil
}

func probeHTTP(ctx context.Context, address string) (int, error) {
	session, protocol := "", ""
	client := &http.Client{}
	send := func(method string, body io.Reader) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, address, body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		if protocol != "" {
			req.Header.Set("Mcp-Protocol-Version", protocol)
		}
		return client.Do(req)
	}
	defer func() {
		if session == "" {
			return
		}
		if resp, err := send(http.MethodDelete, nil); err == nil {
			_ = resp.Body.Close()
		}
	}()
	return mcpHandshake(func(msg mcpMessage) (json.RawMessage, error) {
		body, err := json.Marshal(msg)
		if err != nil {
			return nil, err
		}
		resp, err := send(http.MethodPost, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("the server answered %d", resp.StatusCode)
		}
		if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
			session = id
		}
		if msg.ID == nil {
			return nil, nil
		}
		raw, err := readMCPAnswer(resp, msg)
		if err == nil && msg.Method == "initialize" {
			var hello struct {
				Protocol string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(raw, &hello)
			protocol = hello.Protocol
		}
		return raw, err
	})
}

// readMCPAnswer finds the answer in a response, which is either one JSON
// message or an event stream with the answer somewhere in it.
func readMCPAnswer(resp *http.Response, req mcpMessage) (json.RawMessage, error) {
	body := bufio.NewReader(io.LimitReader(resp.Body, maxMCPMessage))
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if kind != "text/event-stream" {
		var msg mcpMessage
		if err := json.NewDecoder(body).Decode(&msg); err != nil {
			return nil, fmt.Errorf("the answer is not JSON: %w", err)
		}
		if raw, ok, err := msg.answerTo(req); ok {
			return raw, err
		}
		return nil, errors.New("the answer is to another request")
	}
	var data strings.Builder
	for {
		line, err := body.ReadString('\n')
		text := strings.TrimRight(line, "\r\n")
		if value, found := strings.CutPrefix(text, "data:"); found {
			data.WriteString(strings.TrimPrefix(value, " "))
			data.WriteByte('\n')
		}
		if (text == "" || err != nil) && data.Len() > 0 {
			var msg mcpMessage
			if json.Unmarshal([]byte(data.String()), &msg) == nil {
				if raw, ok, answerErr := msg.answerTo(req); ok {
					return raw, answerErr
				}
			}
			data.Reset()
		}
		if err != nil {
			return nil, errors.New("the event stream ended without an answer")
		}
	}
}

// probeStdio starts the server the way the CLI will and talks to it over its
// own stdin and stdout.
func (r *Run) probeStdio(ctx context.Context, server claudeMCPServer) (int, error) {
	command, args, extra, err := mcpExecCommand(server)
	if err != nil {
		return 0, err
	}
	env := slices.Clone(r.agentEnv)
	for name, value := range extra {
		env = append(env, name+"="+value)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	toServer, stdin := io.Pipe()
	stdout, fromServer := io.Pipe()
	stderr := newTailBuffer(4 << 10)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		result, err := r.commander.Run(ctx, Command{Path: command, Args: args, Dir: r.mcpProbeDir(), Env: env,
			Stdin: toServer, Stdout: fromServer, Stderr: stderr, GraceOnCancel: 2 * time.Second})
		if err == nil {
			err = fmt.Errorf("it exited %d", result.ExitCode)
			if lines := stderr.Lines(); len(lines) > 0 {
				err = fmt.Errorf("%w: %s", err, lines[len(lines)-1])
			}
		}
		_ = fromServer.CloseWithError(err)
		_ = toServer.CloseWithError(err)
	}()
	defer func() {
		// End of input is how a stdio server is asked to stop.
		_ = stdin.Close()
		go func() { _, _ = io.Copy(io.Discard, stdout) }()
		select {
		case <-exited:
		case <-time.After(2 * time.Second):
			cancel()
			<-exited
		}
	}()

	type line struct {
		text string
		err  error
	}
	lines := make(chan line)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		reader := bufio.NewReader(stdout)
		for {
			text, err := reader.ReadString('\n')
			select {
			case lines <- line{text, err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return mcpHandshake(func(msg mcpMessage) (json.RawMessage, error) {
		body, err := json.Marshal(msg)
		if err != nil {
			return nil, err
		}
		if _, err := stdin.Write(append(body, '\n')); err != nil {
			return nil, err
		}
		for msg.ID != nil {
			select {
			case got := <-lines:
				var answer mcpMessage
				if json.Unmarshal([]byte(got.text), &answer) == nil {
					if raw, ok, err := answer.answerTo(msg); ok {
						return raw, err
					}
				}
				if got.err != nil {
					return nil, got.err
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return nil, nil
	})
}

// mcpProbeDir is where a server started for a check runs. The launch
// directory does not exist yet, so $HOME stands in for the untrusted case.
func (r *Run) mcpProbeDir() string {
	if r.cfg.Agent == runv1.AgentAntigravity && r.agyTrustsWorkspace() {
		return r.layout.Workspace
	}
	return r.layout.Home
}

// shellQuote is a word for a POSIX shell.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
