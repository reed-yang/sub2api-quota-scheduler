package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// APIAccount is the subset of the admin account DTO the scheduler reads.
type APIAccount struct {
	RateReset     string         `json:"rate_limit_reset_at"`
	TempOff       string         `json:"temp_unschedulable_until"`
	Overload      string         `json:"overload_until"`
	SessionEnd    string         `json:"session_window_end"`
	ErrorMessage  string         `json:"error_message"`
	ID            int64          `json:"id"`
	Name          string         `json:"name"`
	Platform      string         `json:"platform"`
	Type          string         `json:"type"`
	Priority      int            `json:"priority"`
	Status        string         `json:"status"`
	Schedulable   bool           `json:"schedulable"`
	Extra         map[string]any `json:"extra"`
	AccountGroups []struct {
		GroupID  int64 `json:"group_id"`
		Priority int   `json:"priority"`
	} `json:"account_groups"`
}

// APIGroup is the subset of the admin group DTO the scheduler reads.
type APIGroup struct {
	ID                  int64              `json:"id"`
	ModelRouting        map[string][]int64 `json:"model_routing"`
	ModelRoutingEnabled bool               `json:"model_routing_enabled"`
}

type envelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// apiError is an admin API response that failed: a body that is not JSON, a
// status of 300 or more, or a non-zero code. Message is sub2api's own text.
type apiError struct {
	Method, Path string
	Status, Code int
	Message      string
	NonJSON      bool
}

func (e *apiError) Error() string {
	if e.NonJSON {
		return fmt.Sprintf("%s %s: status %d, non-JSON body", e.Method, e.Path, e.Status)
	}
	return fmt.Sprintf("%s %s: status %d code %d: %s", e.Method, e.Path, e.Status, e.Code, e.Message)
}

// AdminClient talks to the sub2api admin API with an admin API key.
type AdminClient struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
	// ProbeHTTP is used for the account test endpoint, which streams a real
	// upstream completion and therefore needs a longer timeout.
	ProbeHTTP *http.Client
}

// NewAdminClient builds a client with a short timeout suitable for loopback.
func NewAdminClient(baseURL, apiKey string) *AdminClient {
	return &AdminClient{BaseURL: baseURL, APIKey: apiKey, HTTP: &http.Client{Timeout: 20 * time.Second}, ProbeHTTP: &http.Client{Timeout: 120 * time.Second}}
}

func (c *AdminClient) do(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("x-api-key", c.APIKey)
	req.Header.Set("User-Agent", "sub2api-quota-scheduler")
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return &apiError{Method: method, Path: path, Status: resp.StatusCode, NonJSON: true}
	}
	if resp.StatusCode >= 300 || env.Code != 0 {
		return &apiError{Method: method, Path: path, Status: resp.StatusCode, Code: env.Code, Message: env.Message}
	}
	if out != nil && len(env.Data) > 0 {
		return json.Unmarshal(env.Data, out)
	}
	return nil
}

// ListGroupAccounts returns every account bound to the group.
func (c *AdminClient) ListGroupAccounts(ctx context.Context, groupID int64) ([]APIAccount, error) {
	var page struct {
		Items []APIAccount `json:"items"`
		Total int64        `json:"total"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/admin/accounts?group=%d&page=1&page_size=200", groupID), nil, &page); err != nil {
		return nil, err
	}
	return page.Items, nil
}

// accountPageSize and maxAccountPages bound ListAllAccounts.
const (
	accountPageSize = 100
	maxAccountPages = 100
)

// ListAllAccounts returns every account sub2api has, across all groups. It
// follows the reported page count and keeps the first copy of an account that
// shifted between pages. Any failed or malformed page fails the whole
// listing, so a partial listing is never taken for a complete one. Errors
// name the page and at most the HTTP status, sub2api's code or an error
// category: these errors reach a log, and sub2api's message or other response
// text can carry account details.
func (c *AdminClient) ListAllAccounts(ctx context.Context) ([]APIAccount, error) {
	var out []APIAccount
	seen := map[int64]bool{}
	for page := 1; page <= maxAccountPages; page++ {
		// Pointers tell a missing or null field from an empty one.
		var p struct {
			Items *[]APIAccount `json:"items"`
			Pages *int          `json:"pages"`
		}
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/admin/accounts?page=%d&page_size=%d", page, accountPageSize), nil, &p); err != nil {
			return nil, listPageError(page, err)
		}
		if p.Items == nil || p.Pages == nil || *p.Pages < 0 {
			return nil, fmt.Errorf("page %d: no items array or page count", page)
		}
		items, pages := *p.Items, *p.Pages
		switch {
		case len(items) == 0 && page == 1 && pages <= 1:
			// sub2api has no accounts; it may report zero pages or one.
			return out, nil
		case len(items) == 0:
			return nil, fmt.Errorf("page %d of %d is empty", page, pages)
		case page > pages:
			return nil, fmt.Errorf("page %d has accounts but the listing reports %d pages", page, pages)
		}
		for _, a := range items {
			if !seen[a.ID] {
				seen[a.ID] = true
				out = append(out, a)
			}
		}
		if page == pages {
			return out, nil
		}
	}
	return nil, fmt.Errorf("account listing has more than %d pages", maxAccountPages)
}

// listPageError reduces a failed page request to the page number plus the
// HTTP status and sub2api's code, or plus an error category.
func listPageError(page int, err error) error {
	var ae *apiError
	var ue *url.Error
	switch {
	case errors.As(err, &ae) && ae.NonJSON:
		return fmt.Errorf("page %d: status %d, non-JSON body", page, ae.Status)
	case errors.As(err, &ae):
		return fmt.Errorf("page %d: status %d code %d", page, ae.Status, ae.Code)
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ue) && ue.Timeout():
		return fmt.Errorf("page %d: timed out", page)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("page %d: canceled", page)
	case errors.As(err, &ue):
		return fmt.Errorf("page %d: request failed", page)
	default:
		return fmt.Errorf("page %d: unreadable response", page)
	}
}

// GetAccount returns one account by id. Only the fields APIAccount declares are
// kept, so the credentials the route also returns are never carried further.
func (c *AdminClient) GetAccount(ctx context.Context, id int64) (APIAccount, error) {
	var a APIAccount
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/admin/accounts/%d", id), nil, &a)
	return a, err
}

// GetGroup returns the group's routing state.
func (c *AdminClient) GetGroup(ctx context.Context, id int64) (APIGroup, error) {
	var g APIGroup
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/admin/groups/%d", id), nil, &g)
	return g, err
}

// SetPriority updates only the global priority of one account.
func (c *AdminClient) SetPriority(ctx context.Context, id int64, priority int) error {
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/admin/accounts/%d", id), map[string]any{"priority": priority}, nil)
}

// SetSchedulable toggles the account's schedulable flag.
func (c *AdminClient) SetSchedulable(ctx context.Context, id int64, v bool) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/admin/accounts/%d/schedulable", id), map[string]any{"schedulable": v}, nil)
}

// SetRouting replaces the group's model routing. An empty map clears it.
func (c *AdminClient) SetRouting(ctx context.Context, groupID int64, routing map[string][]int64, enabled bool) error {
	if routing == nil {
		routing = map[string][]int64{}
	}
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/admin/groups/%d", groupID), map[string]any{"model_routing": routing, "model_routing_enabled": enabled}, nil)
}

// ProbeAccount asks sub2api to send one test message through the account so
// Anthropic starts a new window. The endpoint streams SSE events and reports
// failures as an "error" event with HTTP 200, so the stream is parsed instead
// of trusting the status code.
func (c *AdminClient) ProbeAccount(ctx context.Context, id int64, model string) error {
	body := map[string]any{}
	if model != "" {
		body["model_id"] = model
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/admin/accounts/%d/test", c.BaseURL, id), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("x-api-key", c.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	client := c.ProbeHTTP
	if client == nil {
		client = c.HTTP
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("probe account %d: %w", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("probe account %d: status %d: %s", id, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	// sub2api emits test_complete on plain EOF as well, even when the upstream
	// body carried no SSE at all, so a completion only counts after content.
	sawContent := false
	reader := bufio.NewReader(resp.Body)
	for {
		line, truncated, readErr := readLine(reader, 4<<20)
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "data:") {
			var ev struct {
				Type    string `json:"type"`
				Error   string `json:"error"`
				Success bool   `json:"success"`
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if truncated {
				return fmt.Errorf("probe account %d: oversized event: %.200s", id, payload)
			}
			if json.Unmarshal([]byte(payload), &ev) == nil {
				switch ev.Type {
				case "content":
					sawContent = true
				case "error":
					if ev.Error == "" {
						ev.Error = "unknown error"
					}
					return fmt.Errorf("probe account %d: %s", id, ev.Error)
				case "test_complete":
					if ev.Success && sawContent {
						// Drain to EOF so sub2api's handler finishes with a live
						// request context; it runs its post-test account recovery
						// after the last event, and hanging up early cancels that.
						_, _ = io.Copy(io.Discard, reader)
						return nil
					}
					if ev.Success {
						return fmt.Errorf("probe account %d: test_complete without any content; upstream body was not a completion", id)
					}
					return fmt.Errorf("probe account %d: test_complete without success", id)
				}
			}
		}
		if readErr == io.EOF {
			return fmt.Errorf("probe account %d: stream ended without completion", id)
		}
		if readErr != nil {
			return fmt.Errorf("probe account %d: read stream: %w", id, readErr)
		}
	}
}

// SendRefresh sends one minimal message through sub2api's gateway with a user
// API key. sub2api samples a setup-token account's 7d window only from gateway
// responses, so this is how an account also used outside sub2api gets a fresh
// sample; the key's group must bind that account alone. Success means a 2xx
// JSON message. Errors carry the status and at most 512 bytes of the body,
// never the key.
func (c *AdminClient) SendRefresh(ctx context.Context, apiKey, model string) error {
	raw, err := json.Marshal(map[string]any{
		"model":      model,
		"max_tokens": 1,
		"messages":   []map[string]string{{"role": "user", "content": "hi"}},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/messages", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	client := c.ProbeHTTP
	if client == nil {
		client = c.HTTP
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("refresh message: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("refresh message: status %d: read body: %w", resp.StatusCode, err)
	}
	var msg struct {
		Type string `json:"type"`
	}
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	if ok && json.Unmarshal(body, &msg) == nil && msg.Type == "message" {
		return nil
	}
	snippet := string(body)
	if apiKey != "" {
		// An upstream error could echo the request headers. Redact before
		// the cut, which could otherwise leave a partial key unmatched.
		snippet = strings.ReplaceAll(snippet, apiKey, "[redacted]")
	}
	if len(snippet) > 512 {
		snippet = snippet[:512]
	}
	snippet = strings.TrimSpace(snippet)
	if ok {
		return fmt.Errorf("refresh message: status %d, body is not a message: %s", resp.StatusCode, snippet)
	}
	return fmt.Errorf("refresh message: status %d: %s", resp.StatusCode, snippet)
}

// readLine returns the next line, keeping at most limit bytes of it and
// discarding the rest, so an oversized upstream error cannot abort the read.
// truncated reports whether anything was dropped.
func readLine(r *bufio.Reader, limit int) (line string, truncated bool, err error) {
	var buf []byte
	for {
		chunk, readErr := r.ReadSlice('\n')
		room := limit - len(buf)
		if len(chunk) > room {
			chunk, truncated = chunk[:room], true
		}
		buf = append(buf, chunk...)
		if readErr != bufio.ErrBufferFull {
			return string(buf), truncated, readErr
		}
	}
}

// SnapshotsFromAPI maps live accounts onto the policy accounts, ignoring others.
func SnapshotsFromAPI(cfg *Config, accounts []APIAccount, now time.Time) []AccountSnapshot {
	byID := map[int64]APIAccount{}
	for _, a := range accounts {
		byID[a.ID] = a
	}
	var out []AccountSnapshot
	for i, p := range cfg.Accounts {
		a, ok := byID[p.ID]
		if !ok {
			continue
		}
		s := AccountSnapshot{Policy: p, BaseIndex: i, Priority: a.Priority, Schedulable: a.Schedulable, Status: a.Status}
		for _, g := range a.AccountGroups {
			if g.GroupID == cfg.GroupID {
				s.InGroup = true
			}
		}
		s.Win7d = NormalizeWindow(a.Extra["passive_usage_7d_utilization"], a.Extra["passive_usage_7d_reset"], a.Extra["passive_usage_sampled_at"], now)
		if a.Platform == "openai" {
			s.Win7d = codexWindow(a, "7d", now)
			s.Academic = p.Plan == "sci"
			s.GPT = true
		}
		s.Health = healthWithGrace(a, now, time.Duration(cfg.RateLimitGraceMinutes*float64(time.Minute)))
		s.WinFable = NormalizeWindow(a.Extra["passive_usage_7d_oi_utilization"], a.Extra["passive_usage_7d_oi_reset"], a.Extra["passive_usage_sampled_at"], now)
		out = append(out, s)
	}
	return out
}
