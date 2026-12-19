package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSeparatePlans(t *testing.T) {
	dir := t.TempDir()
	raw := []byte(`{"mode":"apply","group_id":30,"accounts":[{"id":1,"name":"a","kind":"subscription"}],"additional_groups":[{"mode":"plan","group_id":40,"accounts":[{"id":2,"name":"b","kind":"subscription"}]}]}`)
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("unexpected write %s %s", r.Method, r.URL)
		}
		var data any = map[string]any{}
		if r.URL.Path == "/api/v1/admin/accounts" {
			data = map[string]any{"items": []any{
				map[string]any{"id": 1, "priority": 1, "status": "active", "schedulable": true, "account_groups": []any{map[string]any{"group_id": 30}}},
				map[string]any{"id": 2, "priority": 100, "status": "active", "schedulable": true, "account_groups": []any{map[string]any{"group_id": 40}}},
			}, "total": 2}
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data})
	}))
	defer srv.Close()
	ds, err := runGroups(context.Background(), "run", cfg, NewAdminClient(srv.URL, ""), map[int64]string{}, dir, testNow, time.Now)
	if err != nil || len(ds) != 2 || ds[1].Mode != "plan" || len(ds[1].Actions) != 1 {
		t.Fatalf("groups %v err %v", ds, err)
	}
	st, err := LoadState(filepath.Join(dir, "group-40"))
	if err != nil || len(st.LastOrder) != 1 || st.LastOrder[0] != 2 {
		t.Fatal("missing group state")
	}
}

func TestLocalForecast(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forecast.json")
	if err := saveJSON(path, Forecast{P24: 0.2, P48: 0.4, Last: testNow.Add(-weekly), Checked: testNow}); err != nil {
		t.Fatal(err)
	}
	if localForecast(path, testNow) == nil || localForecast(path, testNow.Add(time.Hour)) != nil {
		t.Fatal("forecast freshness")
	}
}

func TestSignalsAndHealth(t *testing.T) {
	cfg := testConfig()
	cfg.forecast = &Forecast{P24: 0.5, P48: 0.8}
	ss := snaps(cfg, liveWindows(), livePriorities())
	for i := range ss {
		ss[i].GPT = true
		ss[i].Win7d = known(20, testNow.Add(100*time.Hour))
	}
	ss[3].Academic = true
	d, err := Evaluate(cfg, ss, GroupRouting{}, State{}, testNow)
	if err != nil || d.TargetOrder[0] != ss[3].Policy.ID {
		t.Fatal("academic rank")
	}
	ss[3].Health = "temp_off"
	d, err = Evaluate(cfg, ss, GroupRouting{}, State{}, testNow)
	if err != nil || d.TargetOrder[len(d.TargetOrder)-1] != ss[3].Policy.ID {
		t.Fatal("health loses to rank")
	}
	a := APIAccount{Platform: "openai", Status: "active", Schedulable: true, Extra: map[string]any{
		"codex_5h_reset_at": testNow.Add(time.Hour).Format(time.RFC3339), "codex_5h_used_percent": 100, "codex_5h_window_minutes": 0}}
	if health(a, testNow) != "ok" {
		t.Fatal("absent short limit")
	}
	a.Extra["codex_5h_window_minutes"] = 300
	if health(a, testNow) != "5h_limited" {
		t.Fatal("5h exhaustion")
	}
	b := APIAccount{Platform: "openai", Status: "active", Schedulable: true, Extra: map[string]any{},
		RateReset: testNow.Add(10 * time.Minute).Format(time.RFC3339)}
	if health(b, testNow) != "rate_limited" || healthWithGrace(b, testNow, 30*time.Minute) != "ok" {
		t.Fatal("short rate limit within grace")
	}
	b.RateReset = testNow.Add(2 * time.Hour).Format(time.RFC3339)
	if healthWithGrace(b, testNow, 30*time.Minute) != "rate_limited" {
		t.Fatal("long rate limit outside grace")
	}
	r := APIAccount{Platform: "openai", Status: "active", Schedulable: true, Extra: map[string]any{
		"relay_health": "exhausted", "relay_checked_at": testNow.Add(-10 * time.Minute).Format(time.RFC3339)}}
	if health(r, testNow) != "relay_down" {
		t.Fatal("fresh relay verdict")
	}
	r.Extra["relay_checked_at"] = testNow.Add(-2 * time.Hour).Format(time.RFC3339)
	if health(r, testNow) != "ok" {
		t.Fatal("stale relay verdict must not demote")
	}
	r.Extra["relay_health"] = "ok"
	if health(r, testNow) != "ok" {
		t.Fatal("stale ok relay verdict")
	}
	delete(r.Extra, "relay_checked_at")
	r.Extra["relay_health"] = "exhausted"
	if health(r, testNow) != "ok" {
		t.Fatal("undated relay verdict")
	}
}

func TestCreditSnapshotAndEvents(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	get := func(q *quotaResult) error {
		calls++
		return json.Unmarshal([]byte(`{"rate_limit_reset_credits":{"available_count":1,"credits":[{"expires_at":"`+testNow.Add(96*time.Hour).Format(time.RFC3339)+`"}]}}`), q)
	}
	readCredit(dir, 5, testNow, get)
	readCredit(dir, 5, testNow.Add(59*time.Minute), get)
	if calls != 1 {
		t.Fatal("credit read repeated")
	}
	a := APIAccount{ID: 5, Status: "active", Schedulable: true, Platform: "openai", Extra: map[string]any{"codex_7d_window_minutes": 43200}}
	r := &Report{dir: dir, decisions: map[int64]AccountDecision{5: {ID: 5, Win7d: known(50, testNow.Add(weekly))}}}
	cfg := Config{GroupID: 8, Accounts: []AccountPolicy{{ID: 5, WatchCredit: true}}, Export: &ExportConfig{Accounts: []ExportAccount{{ID: 5}}}, report: r, metrics: &Metrics{Spikes: map[int64]int{77: 20}}}
	out := BuildUsageExport([]APIAccount{a}, *cfg.Export, testNow)
	enrich(&out, &cfg, []APIAccount{a}, testNow)
	if !out.Accounts[0].Watch || out.Accounts[0].Windows[0].ID != "30d" || len(out.Events) != 2 {
		t.Fatalf("missing alert %v", out)
	}
	r.Events = nil
	r.retain(testNow.Add(time.Hour))
	if len(r.Events) != 1 || r.Events[0].Group != 77 {
		t.Fatal("missed short incident")
	}
	r.Events = nil
	r.retain(testNow.Add(2 * time.Hour))
	if len(r.Events) != 0 {
		t.Fatal("stale incident")
	}
}

func TestReadOnlyRelay(t *testing.T) {
	var extra map[string]any
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != quotaPath(50) {
			t.Errorf("unexpected upstream request %s %s", r.Method, r.URL)
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"rate_limit_reset_credits": map[string]any{"available_count": 1}}})
	}))
	defer src.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			var body struct {
				Extra map[string]any `json:"extra"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			extra = body.Extra
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": APIAccount{ID: 6, Platform: "openai", Type: "apikey", Extra: extra}})
	}))
	defer target.Close()
	a := APIAccount{ID: 50, Platform: "openai", Status: "active", Schedulable: true, Extra: map[string]any{
		"codex_7d_reset_at": testNow.Add(weekly).Format(time.RFC3339), "codex_usage_updated_at": testNow.Format(time.RFC3339), "codex_7d_used_percent": 100}}
	err := (RelayLink{50, 6, "openai"}).copy(context.Background(), &RelaySyncConfig{MaxSampleAgeHours: 3}, NewUpstreamClient(src.URL, ""), NewAdminClient(target.URL, ""), a, t.TempDir(), testNow)
	if err != nil || extra["relay_health"] != "exhausted" || extra["relay_credits"] == nil {
		t.Fatalf("relay %v %v", extra, err)
	}
}
