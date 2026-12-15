package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"
)

type RelayLink struct {
	Source   int64  `json:"source_id"`
	Target   int64  `json:"target_id"`
	Platform string `json:"platform"`
}

func syncLinks(ctx context.Context, cfg *RelaySyncConfig, up *UpstreamClient, local *AdminClient, dir string, now time.Time) error {
	for _, l := range cfg.Links {
		if err := verifySchedulerTarget(cfg.SchedulerConfig(), l.Target); err != nil {
			return err
		}
	}
	email, password := os.Getenv(cfg.UpstreamEmailEnv), os.Getenv(cfg.UpstreamPasswordEnv)
	if email == "" || password == "" {
		return errors.New("missing upstream login")
	}
	accounts, err := up.Accounts(ctx, email, password, now)
	if err != nil {
		return err
	}
	sources := map[int64]APIAccount{}
	for _, a := range accounts {
		sources[a.ID] = a
	}
	var errs []error
	for _, l := range cfg.Links {
		if err := l.copy(ctx, cfg, up, local, sources[l.Source], dir, now); err != nil {
			errs = append(errs, fmt.Errorf("relay target %d: %w", l.Target, err))
		}
	}
	return errors.Join(errs...)
}
func (l RelayLink) copy(ctx context.Context, cfg *RelaySyncConfig, up *UpstreamClient, local *AdminClient, a APIAccount, dir string, now time.Time) error {
	if a.Platform != l.Platform {
		return errors.New("upstream account missing or platform mismatch")
	}
	target, err := local.GetAccount(ctx, l.Target)
	if err != nil || target.Platform != l.Platform || target.Type != "apikey" {
		return errors.New("invalid local relay target")
	}
	extra := map[string]any{"relay_health": health(a, now), "relay_checked_at": now.Format(time.RFC3339Nano), "relay_source_id": a.ID}
	var w Window
	if l.Platform == "openai" {
		cache := readCredit(dir, l.Source, now, func(q *quotaResult) error { return up.do(ctx, http.MethodGet, quotaPath(l.Source), up.token, nil, q) })
		if cache != nil {
			extra["relay_credits"] = cache.Value
			extra["relay_plan"] = cache.Plan
		}
		w = codexWindow(a, "7d", now)
	} else {
		w = NormalizeWindow(a.Extra["passive_usage_7d_utilization"], a.Extra["passive_usage_7d_reset"], a.Extra["passive_usage_sampled_at"], now)
	}
	if w.State == WindowKnown && w.UsedPercent >= 99 {
		extra["relay_health"] = "exhausted"
	}
	if w.State == WindowKnown && now.Sub(w.SampledAt).Hours() <= cfg.MaxSampleAgeHours && !w.SampledAt.After(now.Add(clockSkewMargin)) {
		if l.Platform == "openai" {
			for _, k := range []string{"codex_7d_reset_at", "codex_7d_used_percent", "codex_7d_window_minutes", "codex_usage_updated_at", "codex_5h_used_percent", "codex_5h_window_minutes", "codex_5h_reset_at"} {
				if v, ok := a.Extra[k]; ok {
					extra[k] = v
				}
			}
		} else {
			for _, k := range []string{"passive_usage_7d_utilization", "passive_usage_7d_reset", "passive_usage_sampled_at"} {
				extra[k] = a.Extra[k]
			}
		}
	}
	if err := local.MergeAccountExtra(ctx, l.Target, extra); err != nil {
		return err
	}
	got, err := local.GetAccount(ctx, l.Target)
	if err != nil || got.Extra["relay_checked_at"] != extra["relay_checked_at"] {
		return errors.New("relay update not confirmed")
	}
	fmt.Printf("relay source=%d target=%d health=%s sample=%s\n", l.Source, l.Target, extra["relay_health"], w.SampledAt.Format(time.RFC3339))
	return nil
}
