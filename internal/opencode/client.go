// Package opencode is a minimal client for the shared "opencode serve" HTTP
// API that Gas Town agent sessions run inside.
//
// It exists for one job: terminating orphaned server-side sessions when a
// tmux pane is respawned (gt handoff). A pane respawn replaces the pane's
// frontend process, but the frontend's server-side session inside the shared
// serve survives and keeps taking turns as an orphan — the ghost-race factory
// documented in hq-ccc/hq-53e. The mayor's proven cull recipe (hq-53e,
// 2026-12-04) is: verify the owning frontend PID is dead, export for RCA if
// needed, then DELETE /api/session/<full-id>. This client implements the
// verify-and-delete primitives; ownership decisions live in the caller
// (internal/cmd handoff-reap).
package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// ServiceFileEnv overrides the service-discovery file path (tests).
	ServiceFileEnv = "OPENCODE_SERVICE_FILE"

	// defaultServiceRelPath is where "opencode serve --service" writes its
	// discovery file (url + password) under the user's home. Forward slashes
	// are accepted by filepath.Join on every platform.
	defaultServiceRelPath = ".local/state/opencode/service.json"

	// authUser is the username half of the serve's HTTP Basic auth. The
	// password is the token from the service discovery file.
	authUser = "opencode"

	// defaultTimeout bounds every API call. The reaper runs best-effort in
	// the respawn preamble; a hung serve must never block agent startup.
	defaultTimeout = 10 * time.Second
)

// ErrNotFound is returned when the serve reports a session as missing (HTTP
// 404). DeleteSession treats this as success (idempotent); GetSession callers
// can branch on it to distinguish "already gone" from real failures.
var ErrNotFound = errors.New("session not found")

// ServiceInfo is the parsed ~/.local/state/opencode/service.json discovery file.
type ServiceInfo struct {
	ID       string `json:"id"`
	Version  string `json:"version"`
	URL      string `json:"url"`
	PID      int    `json:"pid"`
	Password string `json:"password"`
}

// ServiceFilePath returns the service discovery file path: $OPENCODE_SERVICE_FILE
// when set, else ~/.local/state/opencode/service.json.
func ServiceFilePath() (string, error) {
	if p := os.Getenv(ServiceFileEnv); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot resolve home directory: %w", err)
	}
	return filepath.Join(home, defaultServiceRelPath), nil
}

// LoadService reads and validates the service discovery file.
func LoadService() (*ServiceInfo, error) {
	path, err := ServiceFilePath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading opencode service file %s: %w", path, err)
	}
	var svc ServiceInfo
	if err := json.Unmarshal(data, &svc); err != nil {
		return nil, fmt.Errorf("parsing opencode service file %s: %w", path, err)
	}
	if svc.URL == "" {
		return nil, fmt.Errorf("opencode service file %s has no url", path)
	}
	if _, err := url.Parse(svc.URL); err != nil {
		return nil, fmt.Errorf("opencode service file %s has invalid url %q: %w", path, svc.URL, err)
	}
	return &svc, nil
}

// SessionInfo is the subset of a serve session object the reaper needs.
type SessionInfo struct {
	ID       string `json:"id"`
	Outcome  string `json:"outcome,omitempty"` // set when the session's run completed (e.g. "succeeded")
	Location struct {
		Directory string `json:"directory"`
	} `json:"location"`
	Time struct {
		Created int64 `json:"created"`
		Updated int64 `json:"updated"`
		Busy    int64 `json:"busy"`
		Idle    int64 `json:"idle"`
	} `json:"time"`
}

// Client talks to one opencode serve instance.
type Client struct {
	svc  *ServiceInfo
	http *http.Client
}

// NewClient loads the discovery file and returns a ready client.
func NewClient() (*Client, error) {
	svc, err := LoadService()
	if err != nil {
		return nil, err
	}
	return NewClientForService(svc, nil), nil
}

// NewClientForService builds a client from an explicit service (tests).
// hc may be nil to use the default HTTP client.
func NewClientForService(svc *ServiceInfo, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: defaultTimeout}
	}
	return &Client{svc: svc, http: hc}
}

// do performs an authenticated request against the serve.
func (c *Client) do(ctx context.Context, method, path string) (*http.Response, error) {
	if !validSessionSegment(path) {
		return nil, fmt.Errorf("invalid path %q", path)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.svc.URL+path, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(authUser, c.svc.Password)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// validSessionSegment rejects path-unsafe characters so session IDs taken from
// records or environment can never alter the request path.
func validSessionSegment(path string) bool {
	if strings.Contains(path, "..") {
		return false
	}
	for _, r := range path {
		if r > 127 {
			return false
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("/?=-_.&%", r):
		default:
			return false
		}
	}
	return true
}

// bodySnippet reads up to n bytes of a response body for error messages.
func bodySnippet(resp *http.Response, n int) string {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, int64(n)))
	return strings.TrimSpace(string(data))
}

// GetSession fetches one session by full ID. Returns ErrNotFound on 404.
//
// The serve returns single-session GETs wrapped in {"data": {...}}; older/
// alternate builds may return the bare object. Both shapes are accepted.
func (c *Client) GetSession(ctx context.Context, sessionID string) (*SessionInfo, error) {
	resp, err := c.do(ctx, http.MethodGet, "/api/session/"+sessionID)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("GET /api/session/%s: %s: %s", sessionID, resp.Status, bodySnippet(resp, 200))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading session %s response: %w", sessionID, err)
	}
	// Wrapped shape: {"data": {...}}.
	var wrapped struct {
		Data SessionInfo `json:"data"`
	}
	if err := json.Unmarshal(body, &wrapped); err == nil && wrapped.Data.ID != "" {
		info := wrapped.Data
		return &info, nil
	}
	// Bare shape: {...} at top level.
	var sess SessionInfo
	if err := json.Unmarshal(body, &sess); err != nil {
		return nil, fmt.Errorf("decoding session %s: %w", sessionID, err)
	}
	if sess.ID == "" {
		// Neither shape carried an ID — treat as not found rather than
		// handing the caller a zero session (fail safe downstream).
		return nil, ErrNotFound
	}
	return &sess, nil
}

// SessionCursor is the pagination cursor of the session-list endpoint.
type SessionCursor struct {
	Previous string `json:"previous"`
	Next     string `json:"next"`
}

// SessionListPage is one page of the session-list response.
type SessionListPage struct {
	Data   []SessionInfo  `json:"data"`
	Cursor *SessionCursor `json:"cursor"`
}

// ListSessions fetches sessions from the serve, following pagination cursors
// for up to maxPages pages (<=0 means 1). A mid-walk failure returns the
// error — callers must fail safe (never guess a partial session set).
func (c *Client) ListSessions(ctx context.Context, maxPages int) ([]SessionInfo, error) {
	if maxPages <= 0 {
		maxPages = 1
	}
	var out []SessionInfo
	cursor := ""
	for page := 0; page < maxPages; page++ {
		path := "/api/session"
		if cursor != "" {
			path += "?cursor=" + url.QueryEscape(cursor)
		}
		resp, err := c.do(ctx, http.MethodGet, path)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 400 {
			body := bodySnippet(resp, 200)
			resp.Body.Close()
			return nil, fmt.Errorf("GET %s: %s: %s", path, resp.Status, body)
		}
		var pageData SessionListPage
		err = json.NewDecoder(resp.Body).Decode(&pageData)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decoding session list page %d: %w", page, err)
		}
		out = append(out, pageData.Data...)
		if pageData.Cursor == nil || pageData.Cursor.Next == "" {
			break
		}
		cursor = pageData.Cursor.Next
	}
	return out, nil
}

// InterruptSession stops in-flight work for a session without deleting it
// (hq-53e cull recipe: interrupt?resume=false before delete). Best-effort:
// callers may ignore errors; a session that cannot be interrupted is still
// deletable.
func (c *Client) InterruptSession(ctx context.Context, sessionID string) error {
	resp, err := c.do(ctx, http.MethodPost, "/api/session/"+sessionID+"/interrupt?resume=false")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("interrupt %s: %s: %s", sessionID, resp.Status, bodySnippet(resp, 200))
	}
	return nil
}

// DeleteSession removes a session from the shared serve. Idempotent: a 404
// (already gone) is reported as success.
func (c *Client) DeleteSession(ctx context.Context, sessionID string) error {
	resp, err := c.do(ctx, http.MethodDelete, "/api/session/"+sessionID)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("DELETE /api/session/%s: %s: %s", sessionID, resp.Status, bodySnippet(resp, 200))
	}
	return nil
}
