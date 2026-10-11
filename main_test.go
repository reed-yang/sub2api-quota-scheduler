package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunOnceShadowNeverWrites(t *testing.T) {
	var rec []recorded
	srv := newServer(t, &rec)
	defer srv.Close()
	cfg := testConfig()
	cfg.Accounts = cfg.Accounts[4:] // only my-sub, present in the fake server
	cfg.Accounts = append(cfg.Accounts, AccountPolicy{ID: 9, Name: "relay", Kind: "relay"})
	cfg.Mode = "shadow"
	dir := t.TempDir()
	now := time.Date(2026, 9, 4, 0, 22, 0, 0, time.UTC)
	d, err := runOnce(context.Background(), cfg, NewAdminClient(srv.URL, "k"), nil, dir, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Actions) == 0 {
		t.Fatalf("expected priority actions, got none: %+v", d)
	}
	for _, r := range rec {
		if r.Method != "GET" {
			t.Fatalf("shadow mode wrote: %+v", r)
		}
	}
	if s, _ := LoadState(dir); len(s.LastOrder) != 2 {
		t.Fatalf("state not saved: %+v", s)
	}
}

func TestRunOnceApplyWritesActions(t *testing.T) {
	var rec []recorded
	srv := newServer(t, &rec)
	defer srv.Close()
	cfg := testConfig()
	cfg.Accounts = append(cfg.Accounts[4:], AccountPolicy{ID: 9, Name: "relay", Kind: "relay"})
	cfg.Mode = "apply"
	now := time.Date(2026, 9, 4, 0, 22, 0, 0, time.UTC)
	if _, err := runOnce(context.Background(), cfg, NewAdminClient(srv.URL, "k"), nil, t.TempDir(), true, now); err != nil {
		t.Fatal(err)
	}
	writes := 0
	for _, r := range rec {
		if r.Method == "PUT" && r.Path == "/api/v1/admin/accounts/1" {
			writes++
		}
	}
	if writes != 1 {
		t.Fatalf("expected one priority write for account 1, got %d: %+v", writes, rec)
	}
}

func probeRunConfig(mode string) *Config {
	cfg := testConfig()
	cfg.Accounts = append(cfg.Accounts[4:], AccountPolicy{ID: 9, Name: "relay", Kind: "relay"})
	cfg.Accounts[0].ProbeExempt = false
	cfg.Mode = mode
	cfg.RestartIdleWindows = true
	return cfg
}

func countProbes(rec []recorded) int {
	n := 0
	for _, r := range rec {
		if r.Method == "POST" && r.Path == "/api/v1/admin/accounts/1/test" {
			n++
		}
	}
	return n
}

func TestRunOnceShadowPlansProbeButNeverSendsIt(t *testing.T) {
	var rec []recorded
	now := time.Date(2026, 9, 6, 5, 22, 0, 0, time.UTC)
	srv := newServerWithReset(t, &rec, now.Add(-24*time.Hour).Unix())
	defer srv.Close()
	d, err := runOnce(context.Background(), probeRunConfig("shadow"), NewAdminClient(srv.URL, "k"), nil, t.TempDir(), false, now)
	if err != nil {
		t.Fatal(err)
	}
	var probe *Action
	for i := range d.Actions {
		if d.Actions[i].Type == "probe" {
			probe = &d.Actions[i]
		}
	}
	if probe == nil || probe.AccountID != 1 || probe.Result != "" {
		t.Fatalf("expected a planned probe, got %+v", d.Actions)
	}
	if countProbes(rec) != 0 {
		t.Fatalf("shadow mode sent a probe: %+v", rec)
	}
	if len(d.State.Probes) != 0 {
		t.Fatalf("shadow mode must not record probes: %+v", d.State.Probes)
	}
}

func TestRunOnceApplySendsProbeThenEstimatesWindow(t *testing.T) {
	var rec []recorded
	now := time.Date(2026, 9, 6, 5, 22, 0, 0, time.UTC)
	ended := now.Add(-24 * time.Hour)
	srv := newStatefulServer(t, &rec, ended.Unix())
	defer srv.Close()
	dir := t.TempDir()
	cfg := probeRunConfig("apply")
	d, err := runOnce(context.Background(), cfg, NewAdminClient(srv.URL, "k"), nil, dir, true, now)
	if err != nil {
		t.Fatal(err)
	}
	if countProbes(rec) != 1 {
		t.Fatalf("expected exactly one probe, got %d: %+v", countProbes(rec), rec)
	}
	var probe *Action
	for i := range d.Actions {
		if d.Actions[i].Type == "probe" {
			probe = &d.Actions[i]
		}
	}
	if probe == nil || !strings.HasPrefix(probe.Result, "sent; window estimated to reset at 2026-09-13T06:00:00Z") {
		t.Fatalf("probe result: %+v", probe)
	}
	if last := d.Actions[len(d.Actions)-1]; last.Type != "probe" {
		t.Fatalf("probe must run after ordering writes: %+v", d.Actions)
	}
	st, err := LoadState(dir)
	if err != nil || !st.Probes[1].OK || st.Probes[1].At != now.Unix() || st.Probes[1].BaselineReset != ended.Unix() || st.Probes[1].BaselineSampledAt == 0 {
		t.Fatalf("probe not persisted with its baseline: %+v err=%v", st.Probes, err)
	}
	for _, w := range d.Warnings {
		if strings.HasPrefix(w, "apply:") {
			t.Fatalf("unexpected apply warning: %v", d.Warnings)
		}
	}
	// Five minutes later: estimated window, no second probe, no writes at all.
	rec = rec[:0]
	d2, err := runOnce(context.Background(), cfg, NewAdminClient(srv.URL, "k"), nil, dir, true, now.Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if countProbes(rec) != 0 {
		t.Fatalf("second run must not probe again: %+v", rec)
	}
	for _, a := range d2.Accounts {
		if a.ID == 1 && (a.Win7d.State != WindowEstimated || a.Urgent) {
			t.Fatalf("expected estimated window: %+v", a)
		}
	}
	if len(d2.Actions) != 0 || len(d2.TargetOrder) != len(d.TargetOrder) || d2.TargetOrder[0] != d.TargetOrder[0] {
		t.Fatalf("steady state must produce no actions and the same order: %+v vs %+v", d2.Actions, d.TargetOrder)
	}
	for _, r := range rec {
		if r.Method != "GET" {
			t.Fatalf("unexpected write on steady state: %+v", r)
		}
	}
}

func TestApplySkipsProbeWhenRunContextIsDone(t *testing.T) {
	var rec []recorded
	srv := newServer(t, &rec)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	now := time.Date(2026, 9, 6, 5, 22, 0, 0, time.UTC)
	d := Decision{GroupID: 12, State: State{Probes: map[int64]ProbeRecord{}}, Actions: []Action{{Type: "probe", AccountID: 1, Model: "m"}}}
	errs := Apply(ctx, NewAdminClient(srv.URL, "k"), &d, now)
	if len(errs) != 1 || len(d.State.Probes) != 0 || !strings.HasPrefix(d.Actions[0].Result, "skipped: ") || countProbes(rec) != 0 {
		t.Fatalf("errs=%v decision=%+v rec=%+v", errs, d, rec)
	}
}

func TestApplyRecordsFailedProbeForCooldown(t *testing.T) {
	var rec []recorded
	srv := newServer(t, &rec)
	defer srv.Close()
	now := time.Date(2026, 9, 6, 5, 22, 0, 0, time.UTC)
	d := Decision{GroupID: 12, State: State{}, Actions: []Action{{Type: "probe", AccountID: 2, Model: "m"}}}
	errs := Apply(context.Background(), NewAdminClient(srv.URL, "k"), &d, now)
	if len(errs) != 1 || d.State.Probes[2].OK || d.State.Probes[2].At != now.Unix() || !strings.HasPrefix(d.Actions[0].Result, "failed: ") {
		t.Fatalf("errs=%v decision=%+v", errs, d)
	}
}

const refreshKey = "sk-refresh-account-1"

var refreshNow = time.Date(2026, 10, 11, 9, 0, 0, 0, time.UTC)

// refreshRunConfig puts the relay first in the base order, so only an urgent
// window can rank my-sub (account 1, which has a refresh key) ahead of it.
func refreshRunConfig(mode string) *Config {
	cfg := testConfig()
	cfg.Accounts = []AccountPolicy{{ID: 9, Name: "relay", Kind: "relay"}, cfg.Accounts[4]}
	cfg.Accounts[1].RefreshKeyEnv = "SUB2API_QUOTA_SCHEDULER_REFRESH_KEY_1"
	cfg.Mode = mode
	return cfg
}

func countRefreshes(rec []recorded) int {
	n := 0
	for _, r := range rec {
		if r.Method == "POST" && r.Path == "/v1/messages" {
			n++
		}
	}
	return n
}

func TestRunOnceApplyRefreshesStaleWindowThenRanksIt(t *testing.T) {
	var rec []recorded
	srv := newRefreshServer(t, &rec, refreshNow, http.StatusOK, false)
	defer srv.Close()
	dir := t.TempDir()
	d, err := runOnce(context.Background(), refreshRunConfig("apply"), NewAdminClient(srv.URL, "k"), map[int64]string{1: refreshKey}, dir, true, refreshNow)
	if err != nil {
		t.Fatal(err)
	}
	if countRefreshes(rec) != 1 {
		t.Fatalf("expected exactly one refresh, got %+v", rec)
	}
	for _, r := range rec {
		if (r.Path == "/v1/messages") != (r.Key == refreshKey) {
			t.Fatalf("refresh key must go to /v1/messages only: %+v", r)
		}
	}
	var mine AccountDecision
	for _, a := range d.Accounts {
		if a.ID == 1 {
			mine = a
		}
	}
	if !mine.Urgent || mine.TargetPriority != 1 || mine.Win7d.State != WindowKnown {
		t.Fatalf("refreshed account must rank on its fresh sample: %+v", mine)
	}
	promoted := false
	for _, a := range d.Actions {
		if a.Type == "set_priority" && a.AccountID == 1 && a.To == 1 && strings.HasPrefix(a.Reason, "urgent") {
			promoted = true
		}
		if a.Type == "refresh" {
			t.Fatalf("refreshes must not be actions: %+v", d.Actions)
		}
	}
	if !promoted {
		t.Fatalf("expected an urgent set_priority for account 1: %+v", d.Actions)
	}
	want := "sent; sampled 7d 40.0% reset " + refreshNow.Add(30*time.Hour).Format(time.RFC3339)
	if len(d.Refreshes) != 1 || d.Refreshes[0].Type != "refresh" || d.Refreshes[0].AccountID != 1 || d.Refreshes[0].Result != want {
		t.Fatalf("refreshes=%+v", d.Refreshes)
	}
	for _, w := range d.Warnings {
		if strings.HasPrefix(w, "apply:") || strings.HasPrefix(w, "refresh") {
			t.Fatalf("unexpected warning: %v", d.Warnings)
		}
	}
	st, err := LoadState(dir)
	if err != nil || st.Refreshes[1] != refreshNow.Unix() {
		t.Fatalf("refresh attempt not persisted: %+v err=%v", st.Refreshes, err)
	}
	for _, f := range []string{stateFile, decisionsFile} {
		raw, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil || strings.Contains(string(raw), refreshKey) {
			t.Fatalf("%s must exist and never carry the key: err=%v", f, err)
		}
	}
}

func TestRunOnceDryRunNeverSendsRefresh(t *testing.T) {
	// shadow is a dry run; apply without write is the plan command.
	for _, mode := range []string{"shadow", "apply"} {
		var rec []recorded
		srv := newRefreshServer(t, &rec, refreshNow, http.StatusOK, false)
		dir := t.TempDir()
		d, err := runOnce(context.Background(), refreshRunConfig(mode), NewAdminClient(srv.URL, "k"), map[int64]string{1: refreshKey}, dir, false, refreshNow)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if countRefreshes(rec) != 0 {
			t.Fatalf("%s: dry run sent a refresh: %+v", mode, rec)
		}
		if len(d.Refreshes) != 1 || !strings.HasPrefix(d.Refreshes[0].Result, "not sent: dry run") {
			t.Fatalf("%s: refreshes=%+v", mode, d.Refreshes)
		}
		if st, _ := LoadState(dir); len(st.Refreshes) != 0 {
			t.Fatalf("%s: dry run must not record a refresh: %+v", mode, st.Refreshes)
		}
	}
}

func TestRunOnceRefreshGatewayErrorIsAWarning(t *testing.T) {
	var rec []recorded
	srv := newRefreshServer(t, &rec, refreshNow, http.StatusServiceUnavailable, false)
	defer srv.Close()
	dir := t.TempDir()
	cfg := refreshRunConfig("apply")
	keys := map[int64]string{1: refreshKey}
	d, err := runOnce(context.Background(), cfg, NewAdminClient(srv.URL, "k"), keys, dir, true, refreshNow)
	if err != nil {
		t.Fatalf("a failed refresh must not fail the run: %v", err)
	}
	if countRefreshes(rec) != 1 || len(d.Refreshes) != 1 || !strings.HasPrefix(d.Refreshes[0].Result, "failed: ") {
		t.Fatalf("refreshes=%+v rec=%+v", d.Refreshes, rec)
	}
	warned := false
	for _, w := range d.Warnings {
		if strings.HasPrefix(w, "refresh account 1:") && strings.Contains(w, "503") {
			warned = true
		}
		if strings.Contains(w, refreshKey) {
			t.Fatalf("warning carries the key: %q", w)
		}
	}
	if !warned {
		t.Fatalf("expected a refresh warning: %v", d.Warnings)
	}
	if st, _ := LoadState(dir); st.Refreshes[1] != refreshNow.Unix() {
		t.Fatalf("failed attempt must be recorded: %+v", st.Refreshes)
	}
	// Within the cooldown the next run does not retry.
	rec = rec[:0]
	if _, err := runOnce(context.Background(), cfg, NewAdminClient(srv.URL, "k"), keys, dir, true, refreshNow.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if countRefreshes(rec) != 0 {
		t.Fatalf("refresh retried within the cooldown: %+v", rec)
	}
}

func TestSendRefreshesSkipsWhenRunContextIsDone(t *testing.T) {
	var rec []recorded
	srv := newRefreshServer(t, &rec, refreshNow, http.StatusOK, false)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	st := State{}
	refreshes := []Action{{Type: "refresh", AccountID: 1, Model: "m"}}
	_, warns := sendRefreshes(ctx, refreshRunConfig("apply"), NewAdminClient(srv.URL, "k"), map[int64]string{1: refreshKey}, refreshes, nil, &st, refreshNow)
	if len(rec) != 0 || len(st.Refreshes) != 0 || !strings.HasPrefix(refreshes[0].Result, "skipped: ") || len(warns) != 1 {
		t.Fatalf("rec=%+v state=%+v refreshes=%+v warns=%v", rec, st, refreshes, warns)
	}
}

func TestRunOnceRefreshKeepsFirstListingWhenSecondLacksAnAccount(t *testing.T) {
	var rec []recorded
	srv := newRefreshServer(t, &rec, refreshNow, http.StatusServiceUnavailable, true)
	defer srv.Close()
	dir := t.TempDir()
	d, err := runOnce(context.Background(), refreshRunConfig("apply"), NewAdminClient(srv.URL, "k"), map[int64]string{1: refreshKey}, dir, true, refreshNow)
	if err != nil {
		t.Fatalf("an incomplete second listing must not fail the run and lose the attempt: %v", err)
	}
	if countRefreshes(rec) != 1 {
		t.Fatalf("expected one refresh: %+v", rec)
	}
	warned := false
	for _, w := range d.Warnings {
		if strings.HasPrefix(w, "list accounts after refresh:") && strings.Contains(w, "missing from live accounts") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("expected a second-listing warning: %v", d.Warnings)
	}
	if st, _ := LoadState(dir); st.Refreshes[1] != refreshNow.Unix() {
		t.Fatalf("sent refresh must be recorded: %+v", st.Refreshes)
	}
}

func TestSendRefreshesLeavesRunTimeForApply(t *testing.T) {
	var mu sync.Mutex
	posts := 0
	// The gateway hangs until the client gives up (or 3s pass), then fails.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/v1/messages" {
			// Reading the body lets the server notice the client hanging up.
			_, _ = io.ReadAll(r.Body)
			mu.Lock()
			posts++
			mu.Unlock()
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	cfg, keys := refreshRunConfig("apply"), map[int64]string{1: refreshKey}
	c := NewAdminClient(srv.URL, "k")

	// Less than the reserve left: nothing is sent and nothing recorded.
	ctx, cancel := context.WithTimeout(context.Background(), refreshReserve/2)
	st := State{}
	refreshes := []Action{{Type: "refresh", AccountID: 1, Model: "m"}}
	_, warns := sendRefreshes(ctx, cfg, c, keys, refreshes, nil, &st, refreshNow)
	cancel()
	mu.Lock()
	sent := posts
	mu.Unlock()
	if sent != 0 || len(st.Refreshes) != 0 || !strings.HasPrefix(refreshes[0].Result, "skipped: ") || len(warns) != 1 {
		t.Fatalf("posts=%d state=%+v refreshes=%+v warns=%v", sent, st, refreshes, warns)
	}

	// Slightly more than the reserve left: the refresh is cut short so the
	// reserve stays available.
	deadline := time.Now().Add(refreshReserve + 300*time.Millisecond)
	ctx, cancel = context.WithDeadline(context.Background(), deadline)
	defer cancel()
	refreshes = []Action{{Type: "refresh", AccountID: 1, Model: "m"}}
	start := time.Now()
	sendRefreshes(ctx, cfg, c, keys, refreshes, nil, &st, refreshNow)
	if elapsed := time.Since(start); elapsed > 2*time.Second || ctx.Err() != nil {
		t.Fatalf("refresh took %s and must stop at the reserve", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	if posts != 1 || st.Refreshes[1] != refreshNow.Unix() || !strings.HasPrefix(refreshes[0].Result, "failed: ") {
		t.Fatalf("posts=%d state=%+v refreshes=%+v", posts, st, refreshes)
	}
}

func TestSampledAgainSeesSampleWithinTheSameSecond(t *testing.T) {
	at := refreshNow.Format(time.RFC3339)
	fiveHourOnly := APIAccount{ID: 1, Extra: map[string]any{"session_window_utilization": 0.1, "passive_usage_sampled_at": at}}
	sevenDay := APIAccount{ID: 1, Extra: map[string]any{"session_window_utilization": 0.1, "passive_usage_7d_utilization": 0.4, "passive_usage_7d_reset": float64(refreshNow.Add(30 * time.Hour).Unix()), "passive_usage_sampled_at": at}}
	later := APIAccount{ID: 1, Extra: map[string]any{"passive_usage_7d_utilization": 0.4, "passive_usage_7d_reset": float64(refreshNow.Add(30 * time.Hour).Unix()), "passive_usage_sampled_at": refreshNow.Add(time.Second).Format(time.RFC3339)}}
	for _, c := range []struct {
		name          string
		before, after APIAccount
		want          bool
	}{
		{"7d fields arrive within the same second", fiveHourOnly, sevenDay, true},
		{"nothing changed", sevenDay, sevenDay, false},
		{"newer sampled_at", sevenDay, later, true},
		{"older sampled_at", later, sevenDay, false},
		{"first sample", APIAccount{ID: 1}, sevenDay, true},
	} {
		if got := sampledAgain(c.before, c.after); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}
