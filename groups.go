package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (c *Config) groups() []*Config {
	out := []*Config{c}
	for i := range c.AdditionalGroups {
		out = append(out, &c.AdditionalGroups[i])
	}
	return out
}

func codexWindow(a APIAccount, period string, now time.Time) Window {
	prefix := "codex_" + period + "_"
	u, ok := toFloat(a.Extra[prefix+"used_percent"])
	r := parseSampledAt(a.Extra[prefix+"reset_at"])
	minutes, _ := toFloat(a.Extra[prefix+"window_minutes"])
	if !ok || !finite(u) || u < 0 || r.IsZero() || (period == "5h" && minutes <= 0) {
		return Window{State: WindowUnknown}
	}
	return NormalizeWindow(u/100, r.Unix(), a.Extra["codex_usage_updated_at"], now)
}

func shortWindow(a APIAccount, now time.Time) Window {
	if a.Platform == "openai" {
		return codexWindow(a, "5h", now)
	}
	return NormalizeWindow(a.Extra["session_window_utilization"], parseSampledAt(a.SessionEnd).Unix(), a.Extra["passive_usage_sampled_at"], now)
}

// relayHealthMaxAge bounds how long a relay-sync health verdict is trusted.
const relayHealthMaxAge = 45 * time.Minute

func health(a APIAccount, now time.Time) string {
	return healthWithGrace(a, now, 0)
}

// healthWithGrace is health, except that a rate limit ending within grace
// does not count.
func healthWithGrace(a APIAccount, now time.Time, grace time.Duration) string {
	if strings.Contains(a.ErrorMessage, "401") {
		return "auth_error"
	}
	if a.Status != "active" {
		return "error_status"
	}
	if !a.Schedulable {
		return "manually_disabled"
	}
	if parseSampledAt(a.TempOff).After(now) || parseSampledAt(a.Overload).After(now) {
		return "temp_off"
	}
	if parseSampledAt(a.RateReset).After(now.Add(grace)) {
		return "rate_limited"
	}
	if w := shortWindow(a, now); w.State == WindowKnown && w.UsedPercent >= 100 {
		return "5h_limited"
	}
	// relay-sync's verdict on the upstream counts only while it is fresh. A
	// stale one means the sync stopped, not that the relay stopped serving:
	// the account is then judged by its own sub2api signals above.
	if h, ok := a.Extra["relay_health"].(string); ok && h != "ok" && now.Sub(parseSampledAt(a.Extra["relay_checked_at"])) <= relayHealthMaxAge {
		return "relay_down"
	}
	return "ok"
}

func (s AccountSnapshot) unhealthy() bool {
	return s.Health != "" && s.Health != "ok" || s.Win7d.State == WindowKnown && s.Win7d.UsedPercent >= 99
}

func saveJSON(path string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if err = os.WriteFile(path+".tmp", raw, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func loadJSON(path string, out any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func runGroups(ctx context.Context, name string, cfg *Config, c *AdminClient, keys map[int64]string, dir string, now time.Time, clock func() time.Time) ([]Decision, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	report := &Report{Schema: 2, Events: []Event{}, Groups: []GroupSummary{}, decisions: map[int64]AccountDecision{}, dir: dir}
	cfg.report = report
	var m Metrics
	if err := loadJSON(filepath.Join(dir, "metrics.json"), &m); err == nil && now.Sub(m.At) >= -time.Minute && now.Sub(m.At) < 10*time.Minute {
		cfg.metrics = &m
		report.MetricsAt = &m.At
	}
	var ds []Decision
	var failures []error
	for _, g := range cfg.groups() {
		g.metrics = cfg.metrics
		stateDir := dir
		if g != cfg {
			stateDir = filepath.Join(dir, fmt.Sprintf("group-%d", g.GroupID))
			if err := os.MkdirAll(stateDir, 0700); err != nil {
				failures = append(failures, err)
				continue
			}
			for _, a := range g.Accounts {
				if a.RefreshKeyEnv != "" {
					keys[a.ID] = os.Getenv(a.RefreshKeyEnv)
				}
			}
		}
		g.logDir = dir
		if name == "run" && g.Signals {
			if report.Signals == nil {
				if path := os.Getenv("QUOTA_FORECAST_FILE"); path != "" {
					report.Signals = localForecast(path, now)
				} else {
					report.Signals = pollForecast(ctx, dir, now)
				}
			}
			g.forecast = report.Signals
			refreshCredits(ctx, c, g, dir, now)
		}
		d, err := runOnce(ctx, g, c, keys, stateDir, name == "run" && g.Mode == "apply", now)
		if err != nil {
			failures = append(failures, fmt.Errorf("group %d: %w", g.GroupID, err))
			continue
		}
		ds = append(ds, d)
		report.record(g, d)
	}
	if name == "run" && cfg.Export != nil && len(ds) > 0 {
		if err := exportUsage(cfg, c, dir, clock); err != nil {
			failures = append(failures, err)
		}
	}
	return ds, errors.Join(failures...)
}
