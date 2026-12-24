// Package mattermost is the chat adapter for a Mattermost server: the bot's
// WebSocket connection, the decoding of what arrives on it, and the handful of
// REST calls the bot makes back.
//
// It is transport, like restapi and mcp. It reports what a post is — who wrote
// it, where, whether it names the bot — and every decision about what to do
// with one is app.Chat's.
//
// The WebSocket connection is outbound, the same direction as everything else
// in this system: the backend dials the chat server as the bot and holds the
// socket open, so a chat server on another network needs an egress rule and no
// ingress. The outgoing-webhook transport (webhook.go) is the one exception,
// and is optional: there the chat server calls the public API.
//
// The bot's access token is the one secret this package holds. It travels in
// the Authorization header of each request and the WebSocket handshake, and
// nowhere else: not in a URL, not in an error, not in a log line.
package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/automagicops/haliphron/backend/app"
)

// Name is the platform's identifier: the chat_triggers key space and the
// created_via of the runs the bot starts.
const Name = "mattermost"

const (
	requestTimeout = 15 * time.Second
	// maxResponseBytes bounds what one REST answer may cost to read. A long
	// thread is the largest thing asked for.
	maxResponseBytes = 32 << 20
	userCacheSize    = 4096
)

// Config is how to reach the server.
type Config struct {
	// BaseURL is the server's address, the same one a browser opens.
	BaseURL *url.URL
	Token   string
	// HTTP is the client to use. Proxy settings and a custom CA arrive through
	// its transport; the default honours HTTPS_PROXY and SSL_CERT_FILE.
	HTTP *http.Client
	// MaxPostRunes is the server's post length limit, MaxPostSize in its
	// configuration.
	MaxPostRunes int
}

// Client is the bot's REST access to the server.
type Client struct {
	base     *url.URL
	token    string
	http     *http.Client
	maxRunes int

	mu    sync.Mutex
	self  User
	users map[string]User // user id → account
}

var _ app.ChatPlatform = (*Client)(nil)

// NewClient returns a client for the server.
func NewClient(cfg Config) *Client {
	h := cfg.HTTP
	if h == nil {
		h = &http.Client{Timeout: requestTimeout}
	}
	maxRunes := cfg.MaxPostRunes
	if maxRunes <= 0 {
		maxRunes = app.DefaultChatPostRunes
	}
	base := *cfg.BaseURL
	base.Path = strings.TrimSuffix(base.Path, "/")
	return &Client{
		base:     &base,
		token:    cfg.Token,
		http:     h,
		maxRunes: maxRunes,
		users:    make(map[string]User),
	}
}

// User is an account as the bot needs one.
//
// The server sanitises what it returns by its privacy settings: the name is
// empty unless "Show Full Name" is on, and the email unless "Show Email
// Address" is, or the bot's account may manage users.
type User struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Email     string `json:"email"`
}

// FullName is the profile's first and last name, empty when it has neither.
func (u User) FullName() string {
	return strings.TrimSpace(strings.TrimSpace(u.FirstName) + " " + strings.TrimSpace(u.LastName))
}

// APIError is a request the server refused.
type APIError struct {
	Status int
	// ID is the server's error identifier, e.g. api.context.permissions.app_error.
	ID      string
	Message string
}

func (e *APIError) Error() string {
	if e.ID != "" {
		return fmt.Sprintf("mattermost: %d %s: %s", e.Status, e.ID, e.Message)
	}
	return fmt.Sprintf("mattermost: %d", e.Status)
}

// Permanent reports whether repeating the request can succeed. A refusal is
// final except for rate limiting and the server's own faults.
func (e *APIError) Permanent() bool {
	return e.Status >= 400 && e.Status < 500 && e.Status != http.StatusTooManyRequests &&
		e.Status != http.StatusRequestTimeout
}

// Name implements app.ChatPlatform.
func (c *Client) Name() string { return Name }

// MaxPostRunes implements app.ChatPlatform.
func (c *Client) MaxPostRunes() int { return c.maxRunes }

// Me reads the bot's own account, and remembers it: it is how the bot
// recognises its own posts and its own mentions.
func (c *Client) Me(ctx context.Context) (User, error) {
	var u User
	if err := c.do(ctx, http.MethodGet, "/api/v4/users/me", nil, &u); err != nil {
		return User{}, err
	}
	c.mu.Lock()
	c.self = u
	c.remember(u)
	c.mu.Unlock()
	return u, nil
}

func (c *Client) me() User {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.self
}

type wirePost struct {
	ID        string         `json:"id"`
	CreateAt  int64          `json:"create_at"`
	DeleteAt  int64          `json:"delete_at"`
	UserID    string         `json:"user_id"`
	ChannelID string         `json:"channel_id"`
	RootID    string         `json:"root_id"`
	Message   string         `json:"message"`
	Type      string         `json:"type"`
	Props     map[string]any `json:"props"`
	// FileIDs are the files attached to the post, and Metadata.Files what the
	// server says about each. A server that sent the ids without the metadata
	// still gets its files fetched, under their ids as names.
	FileIDs  []string `json:"file_ids"`
	Metadata struct {
		Files []wireFile `json:"files"`
	} `json:"metadata"`
}

// wireFile is a file's info as the server reports it.
type wireFile struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	MimeType string `json:"mime_type"`
	DeleteAt int64  `json:"delete_at"`
}

// files is what is attached to a post, in the order the post lists it.
func (p wirePost) files() []app.ChatFile {
	if len(p.FileIDs) == 0 && len(p.Metadata.Files) == 0 {
		return nil
	}
	info := make(map[string]wireFile, len(p.Metadata.Files))
	for _, f := range p.Metadata.Files {
		info[f.ID] = f
	}
	ids := p.FileIDs
	if len(ids) == 0 {
		for _, f := range p.Metadata.Files {
			ids = append(ids, f.ID)
		}
	}
	out := make([]app.ChatFile, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		f, ok := info[id]
		if ok && f.DeleteAt != 0 {
			continue
		}
		name := f.Name
		if name == "" {
			name = id
		}
		out = append(out, app.ChatFile{ID: id, Name: name, MediaType: f.MimeType, SizeBytes: f.Size})
	}
	return out
}

// Thread implements app.ChatPlatform.
func (c *Client) Thread(ctx context.Context, rootID string) ([]app.ChatThreadPost, error) {
	var thread struct {
		Order []string            `json:"order"`
		Posts map[string]wirePost `json:"posts"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v4/posts/"+url.PathEscape(rootID)+"/thread", nil, &thread); err != nil {
		return nil, err
	}

	posts := make([]wirePost, 0, len(thread.Posts))
	for _, p := range thread.Posts {
		if p.DeleteAt == 0 {
			posts = append(posts, p)
		}
	}
	sort.Slice(posts, func(i, j int) bool { return posts[i].CreateAt < posts[j].CreateAt })
	return c.threadPosts(ctx, posts)
}

// threadPosts turns posts, in the order given, into what the rules read.
func (c *Client) threadPosts(ctx context.Context, posts []wirePost) ([]app.ChatThreadPost, error) {
	names, err := c.usernames(ctx, posts)
	if err != nil {
		return nil, err
	}
	self := c.me()
	out := make([]app.ChatThreadPost, 0, len(posts))
	for _, p := range posts {
		kind, _ := p.Props["haliphron_kind"].(string)
		out = append(out, app.ChatThreadPost{
			ID:        p.ID,
			RootID:    p.RootID,
			UserID:    p.UserID,
			Username:  names[p.UserID],
			Text:      p.text(),
			CreatedAt: time.UnixMilli(p.CreateAt),
			FromSelf:  self.ID != "" && p.UserID == self.ID,
			// An incoming webhook posts under the account of whoever created
			// it; the post is still an alert or a pipeline talking, not that
			// person.
			FromBot: fromBot(p) || truthy(p.Props["from_webhook"]),
			Kind:    kind,
			System:  p.system(),
			Files:   p.files(),
		})
	}
	return out, nil
}

// getPost reads one post. It is how a webhook delivery is checked: the
// payload says which post fired it, and the server says what the post is.
func (c *Client) getPost(ctx context.Context, id string) (wirePost, error) {
	var p wirePost
	if err := c.do(ctx, http.MethodGet, "/api/v4/posts/"+url.PathEscape(id), nil, &p); err != nil {
		return wirePost{}, err
	}
	return p, nil
}

// user resolves one author. An account the server does not return is the
// zero User with no error.
func (c *Client) user(ctx context.Context, userID string) (User, error) {
	users, err := c.accounts(ctx, []string{userID})
	if err != nil {
		return User{}, err
	}
	return users[userID], nil
}

// usernames resolves the authors of posts, asking the server only for the ones
// not already known.
func (c *Client) usernames(ctx context.Context, posts []wirePost) (map[string]string, error) {
	ids := make([]string, 0, len(posts))
	for _, p := range posts {
		ids = append(ids, p.UserID)
	}
	users, err := c.accounts(ctx, ids)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(users))
	for id, u := range users {
		names[id] = u.Username
	}
	return names, nil
}

// accounts resolves accounts by id, asking the server only for the ones not
// already known. An id the server does not return maps to the zero User.
func (c *Client) accounts(ctx context.Context, ids []string) (map[string]User, error) {
	out := make(map[string]User)
	var missing []string
	c.mu.Lock()
	for _, id := range ids {
		if _, seen := out[id]; seen || id == "" {
			continue
		}
		if u, ok := c.users[id]; ok {
			out[id] = u
			continue
		}
		out[id] = User{}
		missing = append(missing, id)
	}
	c.mu.Unlock()
	if len(missing) == 0 {
		return out, nil
	}

	var users []User
	if err := c.do(ctx, http.MethodPost, "/api/v4/users/ids", missing, &users); err != nil {
		return nil, err
	}
	c.mu.Lock()
	for _, u := range users {
		if _, asked := out[u.ID]; !asked {
			continue
		}
		out[u.ID] = u
		c.remember(u)
	}
	c.mu.Unlock()
	return out, nil
}

// remember caches an account. The cache is a bound rather than an eviction
// policy: profiles change rarely, and a full cache is simply emptied.
func (c *Client) remember(u User) {
	if u.ID == "" || u.Username == "" {
		return
	}
	if len(c.users) >= userCacheSize {
		clear(c.users)
		if c.self.ID != "" {
			c.users[c.self.ID] = c.self
		}
	}
	c.users[u.ID] = u
}

// Post implements app.ChatPlatform.
func (c *Client) Post(ctx context.Context, p app.ChatPost) (string, error) {
	body := map[string]any{
		"channel_id": p.ChannelID,
		"root_id":    p.RootID,
		"message":    p.Text,
	}
	// Only values this process chose are put into props. Nothing the agent
	// wrote goes here: props drive rendering and integrations on the server,
	// and the agent's text is untrusted.
	if p.RunID != "" || p.Kind != "" {
		body["props"] = map[string]any{
			"haliphron_run_id": string(p.RunID),
			"haliphron_kind":   p.Kind,
		}
	}
	var created wirePost
	if err := c.do(ctx, http.MethodPost, "/api/v4/posts", body, &created); err != nil {
		return "", err
	}
	return created.ID, nil
}

// Edit implements app.ChatPlatform. A patch leaves the props Post set.
func (c *Client) Edit(ctx context.Context, postID string, p app.ChatPost) error {
	return c.do(ctx, http.MethodPut, "/api/v4/posts/"+url.PathEscape(postID)+"/patch",
		map[string]string{"message": p.Text}, nil)
}

// React implements app.ChatPlatform.
func (c *Client) React(ctx context.Context, postID, emoji string) error {
	self := c.me()
	if self.ID == "" {
		var err error
		if self, err = c.Me(ctx); err != nil {
			return err
		}
	}
	return c.do(ctx, http.MethodPost, "/api/v4/reactions", map[string]string{
		"user_id": self.ID, "post_id": postID, "emoji_name": emoji,
	}, nil)
}

// downloadTimeout bounds one file download: a 10 MiB screenshot over a slow
// link, inside the minute the chat handler has for the whole message.
const downloadTimeout = 40 * time.Second

// Download implements app.ChatPlatform: GET /api/v4/files/{id} with the bot's
// token. It reads at most limit+1 bytes, so a file over the cap is detected
// without being read whole, whatever size the server declared.
func (c *Client) Download(ctx context.Context, f app.ChatFile, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()

	path := "/api/v4/files/" + url.PathEscape(f.ID)
	u := *c.base
	u.Path += path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("mattermost: GET %s: %w", path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	// The client's own timeout is sized for a JSON answer; the context above
	// is the bound for a file. Same transport, so the same proxy and CA.
	h := *c.http
	h.Timeout = 0
	resp, err := h.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mattermost: GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized:
		return nil, &app.ChatFileError{Reason: "the bot is not allowed to read it"}
	case resp.StatusCode == http.StatusNotFound:
		return nil, &app.ChatFileError{Reason: "it was deleted"}
	case resp.StatusCode >= 300:
		return nil, fmt.Errorf("GET %s: %w", path, &APIError{Status: resp.StatusCode})
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("mattermost: read %s: %w", path, err)
	}
	return body, nil
}

// do makes one request. Errors name the method, the path and the status — the
// path holds identifiers only — and never the request.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("mattermost: encode %s %s: %w", method, path, err)
		}
		body = bytes.NewReader(encoded)
	}
	u := *c.base
	// A query, when the path carries one, is the URL's and not the path's:
	// it would otherwise be escaped into the path.
	p, query, _ := strings.Cut(path, "?")
	u.Path += p
	u.RawQuery = query
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return fmt.Errorf("mattermost: %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("mattermost: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("mattermost: read %s %s: %w", method, path, err)
	}

	if resp.StatusCode >= 300 {
		apiErr := &APIError{Status: resp.StatusCode}
		var problem struct {
			ID      string `json:"id"`
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &problem) == nil {
			apiErr.ID, apiErr.Message = problem.ID, problem.Message
		}
		return fmt.Errorf("%s %s: %w", method, path, apiErr)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("mattermost: decode %s %s: %w", method, path, err)
	}
	return nil
}

// websocketURL is the server's WebSocket endpoint.
func (c *Client) websocketURL() string {
	u := *c.base
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	default:
		u.Scheme = "ws"
	}
	u.Path += "/api/v4/websocket"
	return u.String()
}
