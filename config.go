package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// AccountPolicy describes one policy account; slice order is the base precedence.
type AccountPolicy struct {
	Plan                string   `json:"plan,omitempty"`
	WatchCredit         bool     `json:"watch_credit,omitempty"`
	ID                  int64    `json:"id"`
	Name                string   `json:"name"`
	Kind                string   `json:"kind"` // "relay" or "subscription"
	CeilingPercent      *float64 `json:"ceiling_percent,omitempty"`
	FableCeilingPercent *float64 `json:"fable_ceiling_percent,omitempty"`
	EnforceCeiling      bool     `json:"enforce_ceiling,omitempty"`
	// DrainExempt keeps the account out of drain routing. Accounts with
	// EnforceCeiling are exempt implicitly.
	DrainExempt bool `json:"drain_exempt,omitempty"`
	// ProbeExempt keeps the account out of idle-window probes, for accounts
	// whose owner starts the window by using it directly.
	ProbeExempt bool `json:"probe_exempt,omitempty"`
	// WindowMaxAgeHours bounds how old a 7d sample may be before the scheduler
	// stops ranking on it. Zero, the default, means no bound, which is right
	// for windows sub2api samples itself: without traffic they cannot change.
	// Set it for accounts whose window is written by an external sync, so a
	// stalled sync degrades to no data instead of to numbers that stopped
	// moving.
	WindowMaxAgeHours float64 `json:"window_max_age_hours,omitempty"`
	// RefreshKeyEnv names the environment variable holding a sub2api API key
	// whose group binds this account alone, used to refresh the account's 7d
	// sample through the gateway. Such an account is never probed and never
	// gets an estimated window.
	RefreshKeyEnv string `json:"refresh_key_env,omitempty"`
}

// skipsProbes reports whether idle-window probes and their estimated windows
// are off for the account. A refreshed account is also used outside sub2api,
// and the estimate assumes nobody else uses the account.
func (a AccountPolicy) skipsProbes() bool {
	return a.ProbeExempt || a.RefreshKeyEnv != ""
}

// Config is the on-disk scheduler configuration.
type Config struct {
	AdditionalGroups           []Config `json:"additional_groups,omitempty"`
	ExternalKeys               []int64  `json:"external_keys,omitempty"`
	Floor                      float64  `json:"floor_percent,omitempty"`
	DailyCap                   float64  `json:"external_daily_cap,omitempty"`
	Signals                    bool     `json:"reset_signals,omitempty"`
	metrics                    *Metrics
	forecast                   *Forecast
	logDir                     string
	report                     *Report
	BaseURL                    string  `json:"base_url"`
	AdminKeyEnv                string  `json:"admin_key_env"`
	Mode                       string  `json:"mode"`
	GroupID                    int64   `json:"group_id"`
	LookaheadHours             float64 `json:"lookahead_hours"`
	MinUrgentHeadroomPercent   float64 `json:"min_urgent_headroom_percent"`
	HysteresisRatio            float64 `json:"hysteresis_ratio"`
	DefaultCeilingPercent      float64 `json:"default_ceiling_percent"`
	DefaultFableCeilingPercent float64 `json:"default_fable_ceiling_percent"`
	FableModelPattern          string  `json:"fable_model_pattern"`
	// RateLimitGraceMinutes ignores a sub2api rate limit that ends within this
	// many minutes: sub2api already skips the account until then, and demoting
	// it only reorders priorities for one or two runs. 0 keeps every limit.
	RateLimitGraceMinutes float64 `json:"rate_limit_grace_minutes,omitempty"`
	// DrainHours enables "drain mode": when a non-exempt subscription resets
	// within this many hours, group routing sends DrainModelPattern to that
	// account alone so existing sessions move onto it too. 0 disables.
	DrainHours        float64 `json:"drain_hours"`
	DrainModelPattern string  `json:"drain_model_pattern"`
	// RestartIdleWindows sends one small probe message through a subscription
	// whose 7-day window ended without a successor, so Anthropic starts the
	// next window instead of leaving the account idle behind the base order.
	RestartIdleWindows bool            `json:"restart_idle_windows"`
	ProbeModel         string          `json:"probe_model"`
	ProbeCooldownHours float64         `json:"probe_cooldown_hours"`
	Accounts           []AccountPolicy `json:"accounts"`
	// Export, when set, makes each run also write a T3 Code usage export of
	// the listed accounts. It is independent of Accounts and of the group.
	Export *ExportConfig `json:"export"`
}

// LoadConfig reads, defaults, and validates a config file.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{}
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.applyDefaults()
	seen := map[int64]bool{cfg.GroupID: true}
	for i := range cfg.AdditionalGroups {
		g := &cfg.AdditionalGroups[i]
		if seen[g.GroupID] || len(g.AdditionalGroups) > 0 || g.Export != nil {
			return nil, errors.New("duplicate group or nested groups/export")
		}
		seen[g.GroupID] = true
		g.BaseURL, g.AdminKeyEnv = cfg.BaseURL, cfg.AdminKeyEnv
		g.applyDefaults()
		if err := g.validate(); err != nil {
			return nil, err
		}
	}
	owners := map[int64]int64{}
	for _, g := range cfg.groups() {
		for _, a := range g.Accounts {
			if prior := owners[a.ID]; prior != 0 && prior != g.GroupID {
				return nil, fmt.Errorf("account %d has global priority and cannot have two policy owners", a.ID)
			}
			owners[a.ID] = g.GroupID
		}
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if c.BaseURL == "" {
		c.BaseURL = "http://127.0.0.1:8080"
	}
	if c.AdminKeyEnv == "" {
		c.AdminKeyEnv = "SUB2API_QUOTA_SCHEDULER_ADMIN_KEY"
	}
	if c.Mode == "" {
		c.Mode = "shadow"
	}
	if c.LookaheadHours == 0 {
		c.LookaheadHours = 72
	}
	if c.MinUrgentHeadroomPercent == 0 {
		c.MinUrgentHeadroomPercent = 5
	}
	if c.HysteresisRatio == 0 {
		c.HysteresisRatio = 0.2
	}
	if c.DefaultCeilingPercent == 0 {
		c.DefaultCeilingPercent = 95
	}
	if c.DefaultFableCeilingPercent == 0 {
		c.DefaultFableCeilingPercent = 95
	}
	if c.FableModelPattern == "" {
		c.FableModelPattern = "claude-fable-*"
	}
	if c.DrainModelPattern == "" {
		c.DrainModelPattern = "claude-*"
	}
	if c.ProbeModel == "" {
		c.ProbeModel = "claude-haiku-4-5-20251001"
	}
	if c.ProbeCooldownHours == 0 {
		c.ProbeCooldownHours = 6
	}
}

func (c *Config) validate() error {
	if c.Mode != "shadow" && c.Mode != "plan" && c.Mode != "apply" {
		return fmt.Errorf("mode must be shadow or apply (plan also accepted), got %q", c.Mode)
	}
	if c.Floor < 0 || c.DailyCap < 0 || (c.DailyCap > 0 && (c.Floor == 0 || len(c.ExternalKeys) == 0)) {
		return errors.New("daily cap requires a positive floor and external keys")
	}
	if c.GroupID <= 0 {
		return errors.New("group_id must be positive")
	}
	if len(c.Accounts) == 0 {
		return errors.New("accounts must not be empty")
	}
	if c.DrainHours < 0 {
		return errors.New("drain_hours must not be negative")
	}
	if c.DrainHours > 0 && c.DrainModelPattern == c.FableModelPattern {
		return errors.New("drain_model_pattern must differ from fable_model_pattern")
	}
	if c.ProbeCooldownHours < 0 {
		return errors.New("probe_cooldown_hours must not be negative")
	}
	seen := map[int64]bool{}
	refreshEnv := map[string]int64{}
	for _, a := range c.Accounts {
		if a.ID <= 0 || a.Name == "" {
			return fmt.Errorf("account %+v needs id and name", a)
		}
		if a.Kind != "relay" && a.Kind != "subscription" {
			return fmt.Errorf("account %d kind must be relay or subscription", a.ID)
		}
		if a.WindowMaxAgeHours < 0 {
			return fmt.Errorf("account %d window_max_age_hours must not be negative", a.ID)
		}
		if seen[a.ID] {
			return fmt.Errorf("duplicate account id %d", a.ID)
		}
		seen[a.ID] = true
		if a.RefreshKeyEnv != "" {
			if a.Kind != "subscription" {
				return fmt.Errorf("account %d refresh_key_env requires kind subscription", a.ID)
			}
			// A shared key means a shared group, where sub2api picks by global
			// priority and cannot pin one account.
			if other, dup := refreshEnv[a.RefreshKeyEnv]; dup {
				return fmt.Errorf("accounts %d and %d share refresh_key_env %s; each needs a key whose group binds it alone", other, a.ID, a.RefreshKeyEnv)
			}
			refreshEnv[a.RefreshKeyEnv] = a.ID
		}
	}
	if c.Export != nil {
		return c.Export.validate()
	}
	return nil
}

func (e *ExportConfig) validate() error {
	if e.Path == "" {
		return errors.New("export path must not be empty")
	}
	if len(e.Accounts) == 0 {
		return errors.New("export accounts must not be empty")
	}
	seen := map[int64]bool{}
	for _, a := range e.Accounts {
		if a.ID <= 0 {
			return fmt.Errorf("export account id must be positive, got %d", a.ID)
		}
		if a.Label == "" {
			return fmt.Errorf("export account %d needs a label", a.ID)
		}
		if seen[a.ID] {
			return fmt.Errorf("duplicate export account id %d", a.ID)
		}
		seen[a.ID] = true
	}
	return nil
}

// Ceiling returns enforced reserves, or full capacity for unreserved accounts.
func (c *Config) Ceiling(a AccountPolicy) (ceiling, fable float64) {
	if !a.EnforceCeiling {
		return 100, 100
	}
	ceiling, fable = c.DefaultCeilingPercent, c.DefaultFableCeilingPercent
	if a.CeilingPercent != nil {
		ceiling = *a.CeilingPercent
	}
	if a.FableCeilingPercent != nil {
		fable = *a.FableCeilingPercent
	}
	return ceiling, fable
}
