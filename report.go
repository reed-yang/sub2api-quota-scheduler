package main

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"time"
)

type Metrics struct {
	Owned  map[int64]bool              `json:"owned"`
	At     time.Time                   `json:"at"`
	Spikes map[int64]int               `json:"spikes"`
	Daily  map[int64]map[int64]float64 `json:"daily"`
}
type Event struct {
	Type    string     `json:"type"`
	Group   int64      `json:"group_id"`
	Account int64      `json:"account_id,omitempty"`
	Since   time.Time  `json:"since"`
	Count   int        `json:"count,omitempty"`
	Used    float64    `json:"used_percent,omitempty"`
	Expiry  *time.Time `json:"expires_at,omitempty"`
	Reset   *time.Time `json:"reset_at,omitempty"`
}
type Report struct {
	Schema    int            `json:"schemaVersion"`
	MetricsAt *time.Time     `json:"metrics_at,omitempty"`
	Signals   *Forecast      `json:"signals"`
	Groups    []GroupSummary `json:"groups"`
	Events    []Event        `json:"alerts"`
	decisions map[int64]AccountDecision
	dir       string
}
type GroupSummary struct {
	ID            int64    `json:"id"`
	Mode          string   `json:"mode"`
	Usable        int      `json:"usable"`
	Known         bool     `json:"headroom_known"`
	Headroom      float64  `json:"headroom_percent"`
	Low           bool     `json:"below_floor"`
	InternalDaily float64  `json:"internal_daily_cost"`
	ExternalDaily float64  `json:"external_daily_cost"`
	HoursLeft     *float64 `json:"estimated_hours_left,omitempty"`
	Cap           float64  `json:"proposed_external_daily_cap,omitempty"`
}
type Details struct {
	Platform  string   `json:"platform"`
	Plan      string   `json:"plan"`
	Health    string   `json:"health"`
	Tier      string   `json:"tier"`
	Credits   *Credits `json:"credits"`
	Recommend bool     `json:"credit_recommend"`
	Watch     bool     `json:"credit_expiring"`
}

func (r *Report) record(g *Config, d Decision) {
	s := GroupSummary{ID: g.GroupID, Mode: g.Mode, Known: true}
	for _, a := range d.Accounts {
		r.decisions[a.ID] = a
		if a.Tier == "unhealthy" || a.Tier == "reserve" || !a.Schedulable {
			continue
		}
		s.Usable++
		if a.Win7d.State == WindowUnknown || a.Win7d.State == WindowEstimated {
			s.Known = false
			continue
		}
		s.Headroom += math.Max(0, a.Headroom)
	}
	if g.metrics != nil {
		for id, cost := range g.metrics.Daily[g.GroupID] {
			external := false
			for _, k := range g.ExternalKeys {
				if id == k {
					external = true
					break
				}
			}
			if external {
				s.ExternalDaily += cost
			} else {
				s.InternalDaily += cost
			}
		}
	}
	s.Low = s.Known && s.Headroom < g.Floor
	if s.Low {
		s.Cap = g.DailyCap
	}
	if s.Known && r.dir != "" {
		s.HoursLeft = estimateHours(r.dir, d, s.Headroom)
	}
	r.Groups = append(r.Groups, s)
}

// Prices do not measure plan capacity. Sum observed consumption in percentage
// points across accounts, dropping negative deltas at resets and long gaps.
func estimateHours(dir string, d Decision, headroom float64) *float64 {
	type sample struct {
		At    time.Time
		Used  map[int64]float64
		Delta float64
		Hours float64
	}
	path := filepath.Join(dir, fmt.Sprintf("demand-%d.json", d.GroupID))
	var history []sample
	_ = loadJSON(path, &history)
	for len(history) > 0 && d.Time.Sub(history[0].At) > weekly {
		history = history[1:]
	}
	cur := sample{At: d.Time, Used: map[int64]float64{}}
	for _, a := range d.Accounts {
		if a.Win7d.State == WindowKnown {
			cur.Used[a.ID] = a.Win7d.UsedPercent
		}
	}
	if n := len(history); n > 0 {
		last := history[n-1]
		gap := d.Time.Sub(last.At)
		if gap < time.Minute {
			return nil
		}
		if gap <= 30*time.Minute {
			for id, u := range cur.Used {
				if before, ok := last.Used[id]; ok {
					cur.Delta += math.Max(0, u-before)
					cur.Hours = gap.Hours()
				}
			}
		}
	}
	history = append(history, cur)
	if saveJSON(path, history) != nil {
		return nil
	}
	var hours, points float64
	for _, s := range history {
		hours += s.Hours
		points += s.Delta
	}
	if hours < 24 || points <= 0 {
		return nil
	}
	left := headroom * hours / points
	return &left
}
func exportWindow(id, kind, label string, w Window) UsageExportWindow {
	v := UsageExportWindow{ID: id, Kind: kind, Label: label, UsedPercent: math.Max(0, math.Min(100, w.UsedPercent)), ResetsAt: w.Reset.UTC().Format(time.RFC3339Nano), State: w.State}
	if !w.SampledAt.IsZero() {
		v.SampledAt = w.SampledAt.UTC().Format(time.RFC3339Nano)
	}
	return v
}
func enrich(out *UsageExport, cfg *Config, accounts []APIAccount, now time.Time) {
	r := cfg.report
	out.Report = r
	live := map[int64]APIAccount{}
	for _, a := range accounts {
		live[a.ID] = a
	}
	policies := map[int64]AccountPolicy{}
	groups := map[int64]int64{}
	for _, g := range cfg.groups() {
		for _, a := range g.Accounts {
			policies[a.ID] = a
			groups[a.ID] = g.GroupID
		}
	}
	entries := map[int64]*UsageExportAccount{}
	first := map[int64]int64{}
	deadline := map[int64]time.Time{}
	for i := range out.Accounts {
		e := &out.Accounts[i]
		id := cfg.Export.Accounts[i].ID
		d, ok := r.decisions[id]
		a, p := live[id], policies[id]
		if !ok || a.ID == 0 {
			continue
		}
		entries[id] = e
		e.Details = &Details{Platform: a.Platform, Plan: p.Plan, Health: d.Health, Tier: d.Tier}
		e.Windows = []UsageExportWindow{}
		if a.Status == "active" && a.Schedulable {
			if d.Win7d.State == WindowKnown && d.Win7d.Reset.After(now) {
				w := exportWindow("7d", "weekly", "7-day", d.Win7d)
				if minutes, _ := toFloat(a.Extra["codex_7d_window_minutes"]); minutes >= 43200 {
					w.ID, w.Kind, w.Label = "30d", "monthly", "30-day"
				}
				e.Windows = append(e.Windows, w)
			}
			if w := shortWindow(a, now); w.State == WindowKnown {
				e.Windows = append(e.Windows, exportWindow("5h", "session", "5-hour", w))
			}
			if d.WinFable.State == WindowKnown {
				e.Windows = append(e.Windows, exportWindow("fable", "other", "Fable", d.WinFable))
			}
		}
		if a.Platform != "openai" {
			continue
		}
		if p.Plan == "relay" {
			raw, _ := json.Marshal(a.Extra["relay_credits"])
			var c Credits
			if json.Unmarshal(raw, &c) == nil && now.Sub(c.ReadAt) < 90*time.Minute {
				e.Credits = &c
			}
		} else {
			var cache creditCache
			if loadJSON(creditPath(r.dir, id), &cache) == nil && cache.Value != nil && now.Sub(cache.Value.ReadAt) < 90*time.Minute {
				e.Credits = cache.Value
			}
		}
		if p.Plan == "sci" || e.Credits == nil || e.Credits.Count < 1 || d.Win7d.State != WindowKnown {
			continue
		}
		gid := groups[id]
		for _, exp := range e.Credits.Expiries {
			if !exp.After(now) {
				continue
			}
			if first[gid] == 0 || exp.Before(deadline[gid]) || exp.Equal(deadline[gid]) && p.Plan == "pro" {
				first[gid], deadline[gid] = id, exp
			}
			if d.Win7d.UsedPercent >= 50 && (p.WatchCredit || exp.Sub(now) <= 48*time.Hour) {
				e.Watch = true
				r.Events = append(r.Events, Event{Type: "credit_expiring", Group: gid, Account: id, Since: now, Expiry: &exp, Reset: &d.Win7d.Reset, Used: d.Win7d.UsedPercent})
			}
			break
		}
	}
	spikes := map[int64]int{}
	if cfg.metrics != nil {
		for id, n := range cfg.metrics.Spikes {
			spikes[id] = n
		}
	}
	for _, g := range r.Groups {
		if g.Usable == 0 {
			r.Events = append(r.Events, Event{Type: "pool_exhausted", Group: g.ID, Since: now, Count: spikes[g.ID]})
			delete(spikes, g.ID)
		}
		if g.Low {
			r.Events = append(r.Events, Event{Type: "pool_low", Group: g.ID, Since: now})
		}
		id := first[g.ID]
		if id == 0 {
			continue
		}
		a := r.decisions[id]
		exp := deadline[g.ID]
		w := a.Win7d
		urgent := exp.Sub(now) <= 48*time.Hour && w.UsedPercent >= 50
		exhausted := w.UsedPercent >= 98 || a.Health == "rate_limited" && w.HoursToReset(now) >= 24
		shortage := g.Known && (g.Usable == 0 || g.HoursLeft != nil && *g.HoursLeft < 24) && g.InternalDaily+g.ExternalDaily > 0
		if urgent || exhausted && shortage && r.Signals != nil && r.Signals.P24 < 0.3 && !r.Signals.Promise {
			entries[id].Recommend = true
			r.Events = append(r.Events, Event{Type: "credit_recommend", Group: g.ID, Account: id, Since: now, Expiry: &exp, Reset: &w.Reset, Used: w.UsedPercent})
		}
	}
	for id, n := range spikes {
		if n >= 20 {
			r.Events = append(r.Events, Event{Type: "pool_exhausted", Group: id, Since: now, Count: n})
		}
	}
	r.retain(now)
}

// An hourly reader must see short incidents even after recovery.
func (r *Report) retain(now time.Time) {
	path := filepath.Join(r.dir, "events.json")
	type episode struct {
		Alert Event
		Last  time.Time
	}
	seen := map[string]episode{}
	_ = loadJSON(path, &seen)
	for _, e := range r.Events {
		key := fmt.Sprintf("%d/%d/%s/%v", e.Group, e.Account, e.Type, e.Expiry)
		prior, ok := seen[key]
		if ok && now.Sub(prior.Last) < 12*time.Minute {
			e.Since = prior.Alert.Since
			e.Count = max(e.Count, prior.Alert.Count)
		}
		seen[key] = episode{e, now}
	}
	r.Events = []Event{}
	for k, x := range seen {
		if now.Sub(x.Last) > 90*time.Minute || x.Alert.Expiry != nil && x.Last != now {
			delete(seen, k)
			continue
		}
		r.Events = append(r.Events, x.Alert)
	}
	_ = saveJSON(path, seen)
}
