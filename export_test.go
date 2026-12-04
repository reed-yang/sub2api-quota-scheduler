package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

var exportNow = time.Date(2026, 12, 4, 5, 0, 0, 0, time.UTC)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestBuildUsageExportAnthropicAndOpenAI(t *testing.T) {
	accounts := []APIAccount{
		{ID: 8, Name: "Team", Platform: "anthropic", Status: "active", Schedulable: true, Extra: map[string]any{
			"passive_usage_7d_utilization": 0.09, "passive_usage_7d_reset": float64(1796446800)}},
		{ID: 3, Name: "Taco", Platform: "openai", Status: "active", Schedulable: true, Extra: map[string]any{
			"codex_7d_used_percent": float64(35), "codex_7d_reset_at": "2026-12-10T15:43:34+08:00"}},
	}
	cfg := ExportConfig{Path: "usage.json", Accounts: []ExportAccount{
		{ID: 8, Label: "my-team", ProviderInstanceID: "claude_xb"},
		{ID: 3, Label: "taco-lab", ProviderInstanceID: "codex_sub2api"},
	}}
	got := mustJSON(t, BuildUsageExport(accounts, cfg, exportNow))
	want := `{"version":1,"accounts":[` +
		`{"id":"sub2api-8","label":"my-team","providerInstanceId":"claude_xb","windows":[{"id":"7d","kind":"weekly","label":"7-day","usedPercent":9,"resetsAt":"2026-12-05T05:00:00Z"}]},` +
		`{"id":"sub2api-3","label":"taco-lab","providerInstanceId":"codex_sub2api","windows":[{"id":"7d","kind":"weekly","label":"7-day","usedPercent":35,"resetsAt":"2026-12-10T07:43:34Z"}]}]}`
	if got != want {
		t.Fatalf("export\n got %s\nwant %s", got, want)
	}
}

// Account 4 in production is in error status with a past reset; a consumer
// must see no window rather than a window at 0%.
func TestBuildUsageExportEmptyWindows(t *testing.T) {
	future := float64(exportNow.Add(48 * time.Hour).Unix())
	past := float64(exportNow.Add(-48 * time.Hour).Unix())
	accounts := []APIAccount{
		{ID: 4, Platform: "anthropic", Status: "error", Schedulable: true, Extra: map[string]any{
			"passive_usage_7d_utilization": 0.5, "passive_usage_7d_reset": past}},
		{ID: 11, Platform: "anthropic", Status: "active", Schedulable: false, Extra: map[string]any{
			"passive_usage_7d_utilization": 0.5, "passive_usage_7d_reset": future}},
		{ID: 1, Platform: "anthropic", Status: "active", Schedulable: true, Extra: map[string]any{
			"passive_usage_7d_utilization": 0.5, "passive_usage_7d_reset": past}},
		{ID: 2, Platform: "openai", Status: "active", Schedulable: true, Extra: map[string]any{}},
		{ID: 3, Platform: "openai", Status: "active", Schedulable: true, Extra: map[string]any{
			"codex_7d_used_percent": float64(10), "codex_7d_reset_at": "not a time"}},
		{ID: 8, Platform: "anthropic", Status: "active", Schedulable: true, Extra: map[string]any{
			"passive_usage_7d_utilization": 0.5}},
	}
	cfg := ExportConfig{Path: "usage.json", Accounts: []ExportAccount{
		{ID: 4, Label: "xb-claude", ProviderInstanceID: "claude_xb"},
		{ID: 11, Label: "ying", ProviderInstanceID: "claude_xb"},
		{ID: 1, Label: "my-sub", ProviderInstanceID: "claude_xb"},
		{ID: 2, Label: "gpt-2", ProviderInstanceID: "codex_sub2api"},
		{ID: 3, Label: "taco-lab", ProviderInstanceID: "codex_sub2api"},
		{ID: 8, Label: "my-team", ProviderInstanceID: "claude_xb"},
		{ID: 14, Label: "my-academic-gpt", ProviderInstanceID: "codex_sub2api"},
	}}
	e := BuildUsageExport(accounts, cfg, exportNow)
	if len(e.Accounts) != len(cfg.Accounts) {
		t.Fatalf("got %d accounts, want %d: %+v", len(e.Accounts), len(cfg.Accounts), e.Accounts)
	}
	for i, a := range e.Accounts {
		if want := fmt.Sprintf("sub2api-%d", cfg.Accounts[i].ID); a.ID != want || a.Label != cfg.Accounts[i].Label {
			t.Fatalf("account %d is %s/%s, want %s/%s (config order)", i, a.ID, a.Label, want, cfg.Accounts[i].Label)
		}
		if a.Windows == nil || len(a.Windows) != 0 {
			t.Fatalf("%s: windows %+v, want an empty list", a.ID, a.Windows)
		}
	}
	if raw := mustJSON(t, e); strings.Contains(raw, "null") || strings.Count(raw, `"windows":[]`) != len(cfg.Accounts) {
		t.Fatalf("every account must serialize windows as []: %s", raw)
	}
}

func TestBuildUsageExportClampsUsedPercent(t *testing.T) {
	reset := exportNow.Add(24 * time.Hour)
	accounts := []APIAccount{
		{ID: 1, Platform: "anthropic", Status: "active", Schedulable: true, Extra: map[string]any{
			"passive_usage_7d_utilization": 1.07, "passive_usage_7d_reset": float64(reset.Unix())}},
		{ID: 2, Platform: "openai", Status: "active", Schedulable: true, Extra: map[string]any{
			"codex_7d_used_percent": float64(-3), "codex_7d_reset_at": reset.Format(time.RFC3339)}},
	}
	cfg := ExportConfig{Path: "usage.json", Accounts: []ExportAccount{{ID: 1, Label: "a"}, {ID: 2, Label: "b"}}}
	e := BuildUsageExport(accounts, cfg, exportNow)
	if got := e.Accounts[0].Windows[0].UsedPercent; got != 100 {
		t.Fatalf("utilization 1.07 gave %v, want 100", got)
	}
	if got := e.Accounts[1].Windows[0].UsedPercent; got != 0 {
		t.Fatalf("used -3 gave %v, want 0", got)
	}
}

// A reader applies exact thresholds (at least 30 points unused, a reset at
// most 24 hours away), so the export must not round either value toward them.
func TestBuildUsageExportKeepsExactUsedPercent(t *testing.T) {
	reset := float64(exportNow.Add(48 * time.Hour).Unix())
	utilization := 0.65004
	accounts := []APIAccount{
		{ID: 1, Platform: "anthropic", Status: "active", Schedulable: true, Extra: map[string]any{
			"passive_usage_7d_utilization": utilization, "passive_usage_7d_reset": reset}},
		{ID: 3, Platform: "openai", Status: "active", Schedulable: true, Extra: map[string]any{
			"codex_7d_used_percent": 70.004, "codex_7d_reset_at": exportNow.Add(48 * time.Hour).Format(time.RFC3339)}},
	}
	cfg := ExportConfig{Path: "usage.json", Accounts: []ExportAccount{{ID: 1, Label: "my-sub"}, {ID: 3, Label: "taco-lab"}}}
	var back UsageExport
	if err := json.Unmarshal([]byte(mustJSON(t, BuildUsageExport(accounts, cfg, exportNow))), &back); err != nil {
		t.Fatal(err)
	}
	if got := back.Accounts[0].Windows[0].UsedPercent; got != utilization*100 || 95-got >= 30 {
		t.Fatalf("utilization 0.65004 exported as %v; 95 minus it must stay below 30", got)
	}
	if got := back.Accounts[1].Windows[0].UsedPercent; got != 70.004 || 100-got >= 30 {
		t.Fatalf("used 70.004 exported as %v; 100 minus it must stay below 30", got)
	}
}

func TestBuildUsageExportKeepsFractionalReset(t *testing.T) {
	reset := exportNow.Add(24*time.Hour + 500*time.Millisecond)
	accounts := []APIAccount{
		{ID: 8, Platform: "anthropic", Status: "active", Schedulable: true, Extra: map[string]any{
			"passive_usage_7d_utilization": 0.09, "passive_usage_7d_reset": float64(reset.UnixMilli()) / 1000}},
		{ID: 3, Platform: "openai", Status: "active", Schedulable: true, Extra: map[string]any{
			"codex_7d_used_percent": float64(35), "codex_7d_reset_at": reset.In(time.FixedZone("CST", 8*3600)).Format(time.RFC3339Nano)}},
	}
	cfg := ExportConfig{Path: "usage.json", Accounts: []ExportAccount{{ID: 8, Label: "my-team"}, {ID: 3, Label: "taco-lab"}}}
	e := BuildUsageExport(accounts, cfg, exportNow)
	for _, a := range e.Accounts {
		if len(a.Windows) != 1 || a.Windows[0].ResetsAt != "2026-12-05T05:00:00.5Z" {
			t.Fatalf("%s: windows %+v, want resetsAt 2026-12-05T05:00:00.5Z", a.ID, a.Windows)
		}
	}
}

func TestBuildUsageExportNeverUsesAccountName(t *testing.T) {
	accounts := []APIAccount{{ID: 2, Name: "someone@example.com", Platform: "openai", Status: "active", Schedulable: true, Extra: map[string]any{
		"codex_7d_used_percent": float64(12), "codex_7d_reset_at": exportNow.Add(time.Hour).Format(time.RFC3339)}}}
	cfg := ExportConfig{Path: "usage.json", Accounts: []ExportAccount{{ID: 2, Label: "gpt-2", ProviderInstanceID: "codex_sub2api"}}}
	raw := mustJSON(t, BuildUsageExport(accounts, cfg, exportNow))
	if strings.Contains(raw, "someone") || strings.Contains(raw, "example.com") {
		t.Fatalf("export carries the sub2api account name: %s", raw)
	}
	if !strings.Contains(raw, `"label":"gpt-2"`) {
		t.Fatalf("export lacks the configured label: %s", raw)
	}
}

func TestListAllAccountsPaginates(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/admin/accounts" || r.Header.Get("x-api-key") != "admin-test" {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"code":404,"message":"nope"}`))
			return
		}
		queries = append(queries, r.URL.RawQuery)
		switch r.URL.Query().Get("page") {
		case "1":
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"id":1},{"id":2}],"total":3,"page":1,"page_size":100,"pages":2}}`))
		case "2":
			// An account moved between pages shows up twice.
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"id":2},{"id":3}],"total":3,"page":2,"page_size":100,"pages":2}}`))
		default:
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"code":400,"message":"bad page"}`))
		}
	}))
	defer srv.Close()
	accts, err := NewAdminClient(srv.URL, "admin-test").ListAllAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, a := range accts {
		ids = append(ids, a.ID)
	}
	if fmt.Sprint(ids) != "[1 2 3]" {
		t.Fatalf("ids %v, want [1 2 3] with the duplicate dropped", ids)
	}
	if fmt.Sprint(queries) != "[page=1&page_size=100 page=2&page_size=100]" {
		t.Fatalf("queries %v, want two pages without a group filter", queries)
	}
}

// pagedServer answers the unscoped account listing with the body given for
// each page number.
func pagedServer(t *testing.T, pages map[string]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := pages[r.URL.Query().Get("page")]
		if !ok {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"code":400,"message":"bad page"}`))
			return
		}
		_, _ = w.Write([]byte(body))
	}))
}

// A page that lacks its data, items or page count, or contradicts the page
// count reported so far, fails the listing instead of ending it early.
func TestListAllAccountsRejectsMalformedPages(t *testing.T) {
	first := `{"code":0,"data":{"items":[{"id":1}],"total":150,"page":1,"page_size":100,"pages":2}}`
	cases := map[string]map[string]string{
		"second page data null":    {"1": first, "2": `{"code":0,"data":null}`},
		"second page without data": {"1": first, "2": `{"code":0}`},
		"items null":               {"1": first, "2": `{"code":0,"data":{"items":null,"pages":2}}`},
		"items missing":            {"1": first, "2": `{"code":0,"data":{"pages":2}}`},
		"pages missing":            {"1": first, "2": `{"code":0,"data":{"items":[{"id":2}]}}`},
		"empty middle page":        {"1": `{"code":0,"data":{"items":[{"id":1}],"pages":3}}`, "2": `{"code":0,"data":{"items":[],"pages":3}}`},
		"page count shrank":        {"1": first, "2": `{"code":0,"data":{"items":[{"id":2}],"pages":1}}`},
		"first page data null":     {"1": `{"code":0,"data":null}`},
		"first page reports more":  {"1": `{"code":0,"data":{"items":[],"pages":2}}`},
		"items without page count": {"1": `{"code":0,"data":{"items":[{"id":1}],"pages":0}}`},
		"negative page count":      {"1": `{"code":0,"data":{"items":[],"pages":-1}}`},
	}
	for name, pages := range cases {
		t.Run(name, func(t *testing.T) {
			srv := pagedServer(t, pages)
			defer srv.Close()
			accts, err := NewAdminClient(srv.URL, "k").ListAllAccounts(context.Background())
			if err == nil {
				t.Fatalf("listing succeeded with %+v; want an error", accts)
			}
		})
	}
}

// An empty listing is valid whether sub2api reports zero pages or one.
func TestListAllAccountsEmpty(t *testing.T) {
	for _, pages := range []string{"0", "1"} {
		srv := pagedServer(t, map[string]string{"1": `{"code":0,"data":{"items":[],"total":0,"page":1,"page_size":100,"pages":` + pages + `}}`})
		accts, err := NewAdminClient(srv.URL, "k").ListAllAccounts(context.Background())
		srv.Close()
		if err != nil || len(accts) != 0 {
			t.Fatalf("pages %s: accounts %+v err %v, want an empty listing", pages, accts, err)
		}
	}
}

func exportRunConfig(path string) *Config {
	cfg := testConfig()
	cfg.Accounts = append(cfg.Accounts[4:], AccountPolicy{ID: 9, Name: "relay", Kind: "relay"})
	cfg.Mode = "shadow"
	cfg.Export = &ExportConfig{Path: path, Accounts: []ExportAccount{
		{ID: 1, Label: "my-sub", ProviderInstanceID: "claude_xb"},
		{ID: 14, Label: "my-academic-gpt", ProviderInstanceID: "codex_sub2api"},
	}}
	return cfg
}

func unscopedListings(rec []recorded) int {
	n := 0
	for _, r := range rec {
		if r.Method == "GET" && strings.HasPrefix(r.Path, "/api/v1/admin/accounts?") && !strings.Contains(r.Path, "group=") {
			n++
		}
	}
	return n
}

func TestRunWritesExport(t *testing.T) {
	now := time.Date(2026, 9, 4, 0, 22, 0, 0, time.UTC)
	for name, abs := range map[string]bool{"relative to the state directory": false, "absolute": true} {
		t.Run(name, func(t *testing.T) {
			var rec []recorded
			srv := newServer(t, &rec)
			defer srv.Close()
			dir := t.TempDir()
			path, want := "usage.json", filepath.Join(dir, "usage.json")
			if abs {
				want = filepath.Join(t.TempDir(), "published.json")
				path = want
			}
			var stderr bytes.Buffer
			if _, err := runCommand(context.Background(), "run", exportRunConfig(path), NewAdminClient(srv.URL, "k"), nil, dir, now, at(now), &stderr); err != nil {
				t.Fatal(err)
			}
			if stderr.Len() != 0 {
				t.Fatalf("unexpected stderr: %s", stderr.String())
			}
			raw, err := os.ReadFile(want)
			if err != nil {
				t.Fatal(err)
			}
			wantJSON := `{"version":1,"accounts":[` +
				`{"id":"sub2api-1","label":"my-sub","providerInstanceId":"claude_xb","windows":[{"id":"7d","kind":"weekly","label":"7-day","usedPercent":32,"resetsAt":"` + time.Unix(1788768000, 0).UTC().Format(time.RFC3339) + `"}]},` +
				`{"id":"sub2api-14","label":"my-academic-gpt","providerInstanceId":"codex_sub2api","windows":[]}]}`
			var e UsageExport
			if err := json.Unmarshal(raw, &e); err != nil || mustJSON(t, e) != wantJSON {
				t.Fatalf("usage.json\n got %s (err %v)\nwant %s", raw, err, wantJSON)
			}
			if unscopedListings(rec) != 1 {
				t.Fatalf("expected one listing without a group filter: %+v", rec)
			}
		})
	}
}

func TestPlanDoesNotWriteExport(t *testing.T) {
	var rec []recorded
	srv := newServer(t, &rec)
	defer srv.Close()
	dir := t.TempDir()
	now := time.Date(2026, 9, 4, 0, 22, 0, 0, time.UTC)
	if _, err := runCommand(context.Background(), "plan", exportRunConfig("usage.json"), NewAdminClient(srv.URL, "k"), nil, dir, now, at(now), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "usage.json")); !os.IsNotExist(err) {
		t.Fatalf("plan wrote the export: %v", err)
	}
	if unscopedListings(rec) != 0 {
		t.Fatalf("plan listed all accounts: %+v", rec)
	}
}

// Without an export block a run makes exactly the requests 0.4.3 made.
func TestRunWithoutExportBlockMakesNoExportRequest(t *testing.T) {
	var rec []recorded
	srv := newServer(t, &rec)
	defer srv.Close()
	dir := t.TempDir()
	cfg := exportRunConfig("usage.json")
	cfg.Export = nil
	if _, err := runCommand(context.Background(), "run", cfg, NewAdminClient(srv.URL, "k"), nil, dir, time.Date(2026, 9, 4, 0, 22, 0, 0, time.UTC), at(time.Date(2026, 9, 4, 0, 22, 0, 0, time.UTC)), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if unscopedListings(rec) != 0 {
		t.Fatalf("run without export listed all accounts: %+v", rec)
	}
	if _, err := os.Stat(filepath.Join(dir, "usage.json")); !os.IsNotExist(err) {
		t.Fatalf("run without export wrote a file: %v", err)
	}
}

// at returns a clock that always reads t.
func at(t time.Time) func() time.Time { return func() time.Time { return t } }

// The export judges each window at the time it lists the accounts, not at the
// start of the run, whose probes and refreshes can take minutes.
func TestExportJudgesWindowsWhenListed(t *testing.T) {
	now := time.Date(2026, 9, 4, 0, 22, 0, 0, time.UTC)
	var rec []recorded
	// Account 1's window resets one second into the run.
	srv := newServerWithReset(t, &rec, now.Add(time.Second).Unix())
	defer srv.Close()
	dir := t.TempDir()
	var stderr bytes.Buffer
	if _, err := runCommand(context.Background(), "run", exportRunConfig("usage.json"), NewAdminClient(srv.URL, "k"), nil, dir, now, at(now.Add(1200*time.Millisecond)), &stderr); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "usage.json"))
	if err != nil {
		t.Fatalf("%v (stderr %s)", err, stderr.String())
	}
	var e UsageExport
	if err := json.Unmarshal(raw, &e); err != nil || e.Accounts[0].ID != "sub2api-1" || len(e.Accounts[0].Windows) != 0 {
		t.Fatalf("usage.json %s (err %v); want sub2api-1 without its expired window", raw, err)
	}
}

// newExportFailingServer serves the fake admin API, except that the unscoped
// account listing answers its second page with the given status and body.
func newExportFailingServer(t *testing.T, rec *[]recorded, status int, page2 string) *httptest.Server {
	t.Helper()
	inner := newServer(t, rec)
	t.Cleanup(inner.Close)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/admin/accounts" && r.URL.Query().Get("group") == "" {
			*rec = append(*rec, recorded{Method: r.Method, Path: r.URL.RequestURI()})
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("page") == "1" {
				_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"id":1,"name":"someone@example.com","platform":"anthropic","status":"active","schedulable":true,"extra":{}}],"total":150,"page":1,"page_size":100,"pages":2}}`))
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(page2))
			return
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
}

// exportSecret stands for account details a sub2api error message can carry.
const exportSecret = "private-label-7f3a"

func TestExportFailureKeepsRunResult(t *testing.T) {
	cases := []struct {
		name, page2, wantErr string
		status               int
	}{
		{"server error", `{"code":500,"message":"account ` + exportSecret + ` failed"}`, "page 2: status 500 code 500", 500},
		{"page without data", `{"code":0,"message":"success","data":null}`, "page 2: ", 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 9, 4, 0, 22, 0, 0, time.UTC)
			var rec []recorded
			srv := newExportFailingServer(t, &rec, tc.status, tc.page2)
			defer srv.Close()

			withDir, withoutDir := t.TempDir(), t.TempDir()
			previous := []byte(`{"version":1,"accounts":[]}` + "\n")
			usage := filepath.Join(withDir, "usage.json")
			if err := os.WriteFile(usage, previous, 0o644); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			dWith, errWith := runCommand(context.Background(), "run", exportRunConfig("usage.json"), NewAdminClient(srv.URL, "k"), nil, withDir, now, at(now), &stderr)
			without := exportRunConfig("usage.json")
			without.Export = nil
			dWithout, errWithout := runCommand(context.Background(), "run", without, NewAdminClient(srv.URL, "k"), nil, withoutDir, now, at(now), &bytes.Buffer{})

			if errWith != nil || errWithout != nil {
				t.Fatalf("run errors: with export %v, without %v", errWith, errWithout)
			}
			if len(dWith.Actions) == 0 || mustJSON(t, dWith) != mustJSON(t, dWithout) {
				t.Fatalf("decision changed by a failed export\nwith    %s\nwithout %s", mustJSON(t, dWith), mustJSON(t, dWithout))
			}
			if got, _ := os.ReadFile(usage); !bytes.Equal(got, previous) {
				t.Fatalf("previous usage.json replaced: %s", got)
			}
			entries, _ := os.ReadDir(withDir)
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			sort.Strings(names)
			if fmt.Sprint(names) != "[decisions.jsonl state.json usage.json]" {
				t.Fatalf("state directory has %v; a temp file was left behind", names)
			}
			msg := stderr.String()
			if !strings.HasPrefix(msg, "export: ") || !strings.Contains(msg, tc.wantErr) {
				t.Fatalf("stderr %q, want an export: line naming %q", msg, tc.wantErr)
			}
			if strings.Contains(msg, "someone@example.com") || strings.Contains(msg, exportSecret) {
				t.Fatalf("stderr %q carries text from sub2api's response", msg)
			}
		})
	}
}

// A run whose policy step fails keeps the last good export untouched and
// returns the same error as a run without an export block.
func TestFailedRunKeepsExport(t *testing.T) {
	var rec []recorded
	srv := newServer(t, &rec)
	defer srv.Close()
	now := time.Date(2026, 9, 4, 0, 22, 0, 0, time.UTC)
	withDir, withoutDir := t.TempDir(), t.TempDir()
	usage := filepath.Join(withDir, "usage.json")
	previous := []byte(`{"version":1,"accounts":[]}` + "\n")
	if err := os.WriteFile(usage, previous, 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(usage, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	missing := func(cfg *Config) *Config {
		cfg.Accounts = append(cfg.Accounts, AccountPolicy{ID: 77, Name: "missing", Kind: "subscription"})
		return cfg
	}
	_, errWith := runCommand(context.Background(), "run", missing(exportRunConfig("usage.json")), NewAdminClient(srv.URL, "k"), nil, withDir, now, at(now), &bytes.Buffer{})
	without := missing(exportRunConfig("usage.json"))
	without.Export = nil
	_, errWithout := runCommand(context.Background(), "run", without, NewAdminClient(srv.URL, "k"), nil, withoutDir, now, at(now), &bytes.Buffer{})
	if errWith == nil || errWithout == nil || errWith.Error() != errWithout.Error() {
		t.Fatalf("run error with export %v, without %v; want the same policy error", errWith, errWithout)
	}
	got, _ := os.ReadFile(usage)
	info, err := os.Stat(usage)
	if err != nil || !bytes.Equal(got, previous) || !info.ModTime().Equal(mtime) {
		t.Fatalf("previous usage.json changed by a failed run: %s (mtime %v, err %v)", got, info.ModTime(), err)
	}
	if unscopedListings(rec) != 0 {
		t.Fatalf("a failed run listed all accounts for the export: %+v", rec)
	}
}

// An export path naming the scheduler's own state file, its temporary file or
// the decision log, in any spelling of the state directory, is an export
// error: the run's files and result stay as they would be without an export.
func TestExportRefusesSchedulerFiles(t *testing.T) {
	now := time.Date(2026, 9, 4, 0, 22, 0, 0, time.UTC)
	cases := map[string]func(dir string) string{
		"state file":      func(string) string { return "state.json" },
		"state temp file": func(string) string { return "state.json.tmp" },
		"decision log":    func(string) string { return "decisions.jsonl" },
		"absolute":        func(dir string) string { return filepath.Join(dir, "state.json") },
		"dot-dot":         func(string) string { return "sub/../decisions.jsonl" },
		"symlinked state dir": func(dir string) string {
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(dir, link); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(link, "state.json")
		},
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			var rec []recorded
			srv := newServer(t, &rec)
			defer srv.Close()
			withDir, withoutDir := t.TempDir(), t.TempDir()
			var stderr bytes.Buffer
			dWith, errWith := runCommand(context.Background(), "run", exportRunConfig(path(withDir)), NewAdminClient(srv.URL, "k"), nil, withDir, now, at(now), &stderr)
			without := exportRunConfig("usage.json")
			without.Export = nil
			dWithout, errWithout := runCommand(context.Background(), "run", without, NewAdminClient(srv.URL, "k"), nil, withoutDir, now, at(now), &bytes.Buffer{})
			if errWith != nil || errWithout != nil || mustJSON(t, dWith) != mustJSON(t, dWithout) {
				t.Fatalf("run changed by the export: errors %v / %v", errWith, errWithout)
			}
			for _, f := range []string{"state.json", "decisions.jsonl"} {
				got, _ := os.ReadFile(filepath.Join(withDir, f))
				want, _ := os.ReadFile(filepath.Join(withoutDir, f))
				if len(want) == 0 || !bytes.Equal(got, want) {
					t.Fatalf("%s overwritten by the export:\n got %s\nwant %s", f, got, want)
				}
			}
			entries, _ := os.ReadDir(withDir)
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			sort.Strings(names)
			if fmt.Sprint(names) != "[decisions.jsonl state.json]" {
				t.Fatalf("state directory has %v", names)
			}
			if !strings.HasPrefix(stderr.String(), "export: ") {
				t.Fatalf("stderr %q, want an export: line", stderr.String())
			}
		})
	}
}

func TestWriteUsageExportAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := UsageExport{Version: 1, Accounts: []UsageExportAccount{{ID: "sub2api-8", Label: "my-team", Windows: []UsageExportWindow{}}}}
	if err := WriteUsageExport(path, e); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v err %v, want 0644", info.Mode().Perm(), err)
	}
	raw, _ := os.ReadFile(path)
	var back UsageExport
	if err := json.Unmarshal(raw, &back); err != nil || mustJSON(t, back) != mustJSON(t, e) {
		t.Fatalf("content %s err %v", raw, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("directory has %d entries, want only usage.json", len(entries))
	}
	if err := WriteUsageExport(filepath.Join(dir, "missing", "usage.json"), e); err == nil {
		t.Fatal("writing into a missing directory must fail")
	}
}
