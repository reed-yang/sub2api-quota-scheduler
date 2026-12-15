package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"
)

type Forecast struct {
	P24       float64   `json:"p24"`
	P48       float64   `json:"p48"`
	Last      time.Time `json:"last_global_reset"`
	Promise   bool      `json:"promise"`
	Checked   time.Time `json:"checked_at"`
	Source    string    `json:"source"`
	Confirmed bool      `json:"confirmed"`
}

// The scheduler unit can reach loopback only. This command runs without any
// account credentials and publishes only the normalized public forecast.
func signalCommand() error {
	state, run := os.Getenv("STATE_DIRECTORY"), os.Getenv("RUNTIME_DIRECTORY")
	if state == "" || run == "" {
		return fmt.Errorf("missing signal directories")
	}
	f := pollForecast(context.Background(), state, time.Now().UTC())
	if f == nil {
		return fmt.Errorf("no current forecast")
	}
	path := filepath.Join(run, "forecast.json")
	if err := saveJSON(path, f); err != nil {
		return err
	}
	return os.Chmod(path, 0644)
}

func localForecast(path string, now time.Time) *Forecast {
	var f Forecast
	if loadJSON(path, &f) != nil || f.P24 < 0 || f.P48 < f.P24 || f.P48 > 1 || f.Last.IsZero() || now.Sub(f.Checked) > 45*time.Minute || f.Checked.After(now.Add(time.Minute)) {
		return nil
	}
	return &f
}

type pollState struct {
	Forecast                 *Forecast
	Next                     time.Time
	Backoff                  time.Duration
	Trigger                  string
	ForecastTag, TimelineTag validators
}
type validators struct{ ETag, Modified string }

func fetchSignal(ctx context.Context, path string, v *validators, out any) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://codex-reset.com/api/"+path, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "sub2api-quota-scheduler/"+version)
	if v.ETag != "" {
		req.Header.Set("If-None-Match", v.ETag)
	}
	if v.Modified != "" {
		req.Header.Set("If-Modified-Since", v.Modified)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	if res.StatusCode == 304 {
		return false, nil
	}
	if res.StatusCode != 200 {
		return false, fmt.Errorf("signal status %d", res.StatusCode)
	}
	if err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out); err != nil {
		return false, err
	}
	*v = validators{res.Header.Get("ETag"), res.Header.Get("Last-Modified")}
	return true, nil
}
func (s *pollState) poll(ctx context.Context, now time.Time) error {
	var data struct {
		Last   time.Time       `json:"last_reset_at"`
		Alert  json.RawMessage `json:"latest_alert"`
		Signal any             `json:"official_signal"`
		Prob   struct {
			P24    *float64 `json:"raw_24h"`
			P48    *float64 `json:"raw_48h"`
			Commit any      `json:"commitment"`
		} `json:"probabilities"`
	}
	tag := s.ForecastTag
	changed, err := fetchSignal(ctx, "forecast", &tag, &data)
	if err != nil {
		return err
	}
	if changed {
		p := data.Prob
		if p.P24 == nil || p.P48 == nil || *p.P24 < 0 || *p.P48 > 1 || *p.P48 < *p.P24 || data.Last.IsZero() {
			return fmt.Errorf("invalid forecast")
		}
		f := &Forecast{P24: *p.P24, P48: *p.P48, Last: data.Last, Promise: p.Commit != nil || data.Signal != nil, Source: "codex-reset.com", Checked: now}
		trigger := data.Last.String() + string(data.Alert)
		if trigger != s.Trigger {
			var timeline struct {
				Events []struct {
					Type      string    `json:"type"`
					Confirmed bool      `json:"confirmed"`
					At        time.Time `json:"announced_at"`
					Scope     string    `json:"scope"`
					Kind      string    `json:"reset_kind"`
				} `json:"events"`
			}
			fresh, err := fetchSignal(ctx, "timeline", &s.TimelineTag, &timeline)
			if err != nil {
				return err
			}
			if fresh {
				for _, e := range timeline.Events {
					if e.Type == "reset" && e.Scope == "global" && e.Kind == "hard" && e.Confirmed && e.At.Sub(f.Last).Abs() < 12*time.Hour {
						f.Confirmed = true
					}
				}
			} else if s.Forecast != nil && s.Forecast.Last.Equal(f.Last) {
				f.Confirmed = s.Forecast.Confirmed
			}
			s.Trigger = trigger
		} else if s.Forecast != nil {
			f.Confirmed = s.Forecast.Confirmed
		}
		s.Forecast = f
		s.ForecastTag = tag
	}
	if s.Forecast != nil {
		s.Forecast.Checked = now
	}
	return nil
}

func pollForecast(ctx context.Context, dir string, now time.Time) *Forecast {
	path := filepath.Join(dir, "signals.json")
	var s pollState
	_ = loadJSON(path, &s)
	if !now.Before(s.Next) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := s.poll(ctx, now); err != nil {
			fmt.Fprintln(os.Stderr, "reset signal unavailable")
			s.Backoff = min(4*time.Hour, max(30*time.Minute, s.Backoff*2))
		} else {
			s.Backoff = 0
		}
		s.Next = now.Add(max(15*time.Minute, s.Backoff))
		if saveJSON(path, s) != nil {
			return nil
		}
	}
	if s.Forecast == nil || now.Sub(s.Forecast.Checked) > 45*time.Minute || now.Before(s.Forecast.Checked) {
		return nil
	}
	return s.Forecast
}

// Keep only count and deadlines. The quota API also returns identity and credit IDs.
type Credits struct {
	Count    int         `json:"available_count"`
	Expiries []time.Time `json:"expiries"`
	ReadAt   time.Time   `json:"read_at"`
}
type quotaResult struct {
	Credits *struct {
		Count int `json:"available_count"`
		Items []struct {
			Expiry time.Time `json:"expires_at"`
		} `json:"credits"`
	} `json:"rate_limit_reset_credits"`
	Plan string `json:"plan_type"`
}

func (q quotaResult) snapshot(now time.Time) *Credits {
	if q.Credits == nil {
		return nil
	}
	c := &Credits{Count: q.Credits.Count, ReadAt: now, Expiries: []time.Time{}}
	for _, x := range q.Credits.Items {
		if x.Expiry.After(now) {
			c.Expiries = append(c.Expiries, x.Expiry)
		}
	}
	sort.Slice(c.Expiries, func(i, j int) bool { return c.Expiries[i].Before(c.Expiries[j]) })
	return c
}

type creditCache struct {
	Attempt time.Time
	Value   *Credits
	Plan    string
}

func creditPath(dir string, id int64) string {
	return filepath.Join(dir, fmt.Sprintf("credits-%d.json", id))
}
func readCredit(dir string, id int64, now time.Time, get func(*quotaResult) error) *creditCache {
	path := creditPath(dir, id)
	var cached creditCache
	_ = loadJSON(path, &cached)
	if now.Sub(cached.Attempt) >= time.Hour {
		cached.Attempt = now
		if saveJSON(path, cached) != nil {
			return nil
		}
		var q quotaResult
		if get(&q) == nil && q.Credits != nil {
			cached.Value = q.snapshot(now)
			cached.Plan = q.Plan
			if saveJSON(path, cached) != nil {
				return nil
			}
		} else {
			fmt.Fprintf(os.Stderr, "credit read failed for account %d\n", id)
		}
	}
	if cached.Value == nil || now.Sub(cached.Value.ReadAt) > 90*time.Minute {
		return nil
	}
	return &cached
}
func quotaPath(id int64) string { return fmt.Sprintf("/api/v1/admin/openai/accounts/%d/quota", id) }
func refreshCredits(ctx context.Context, c *AdminClient, g *Config, dir string, now time.Time) {
	for i, a := range g.Accounts {
		if a.Plan == "relay" {
			continue
		}
		cached := readCredit(dir, a.ID, now, func(q *quotaResult) error { return c.do(ctx, http.MethodGet, quotaPath(a.ID), nil, q) })
		if cached != nil && cached.Plan != "" {
			g.Accounts[i].Plan = cached.Plan
		}
	}
}
