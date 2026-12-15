package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ExportConfig selects the accounts written to the T3 Code usage export.
type ExportConfig struct {
	// Path is relative to the state directory unless absolute.
	Path     string          `json:"path"`
	Accounts []ExportAccount `json:"accounts"`
}

// ExportAccount maps one sub2api account onto an entry of the export. Label is
// the only name the export carries; sub2api's account name is never written,
// since it can be an email address.
type ExportAccount struct {
	ID                 int64  `json:"id"`
	Label              string `json:"label"`
	ProviderInstanceID string `json:"provider_instance_id"`
}

// UsageExport is the document T3 Code reads from an HTTP usage source.
type UsageExport struct {
	*Report
	Version  int                  `json:"version"`
	Accounts []UsageExportAccount `json:"accounts"`
}

// UsageExportAccount is one account of a UsageExport.
type UsageExportAccount struct {
	*Details
	ID                 string              `json:"id"`
	Label              string              `json:"label"`
	ProviderInstanceID string              `json:"providerInstanceId,omitempty"`
	Windows            []UsageExportWindow `json:"windows"`
}

// UsageExportWindow is one quota window of an exported account.
type UsageExportWindow struct {
	SampledAt   string      `json:"sampledAt,omitempty"`
	State       WindowState `json:"state,omitempty"`
	ID          string      `json:"id"`
	Kind        string      `json:"kind"`
	Label       string      `json:"label"`
	UsedPercent float64     `json:"usedPercent"`
	ResetsAt    string      `json:"resetsAt"`
}

// exportTimeout bounds the export independently of the run context, which
// probes and refreshes may already have used up.
const exportTimeout = 30 * time.Second

// ResolvedPath returns the export path, joined to stateDir when relative.
func (e ExportConfig) ResolvedPath(stateDir string) string {
	if filepath.IsAbs(e.Path) {
		return e.Path
	}
	return filepath.Join(stateDir, e.Path)
}

// BuildUsageExport turns the account listing into the export, one entry per
// configured account in config order. An account gets its 7-day window only
// when it is active and schedulable and its window has a usage value and a
// reset in the future; otherwise, including when it is missing from the
// listing, it gets no window, so a consumer never mistakes it for 0% used.
func BuildUsageExport(accounts []APIAccount, cfg ExportConfig, now time.Time) UsageExport {
	byID := map[int64]APIAccount{}
	for _, a := range accounts {
		byID[a.ID] = a
	}
	out := UsageExport{Version: 1, Accounts: []UsageExportAccount{}}
	for _, c := range cfg.Accounts {
		entry := UsageExportAccount{ID: fmt.Sprintf("sub2api-%d", c.ID), Label: c.Label, ProviderInstanceID: c.ProviderInstanceID, Windows: []UsageExportWindow{}}
		if a, ok := byID[c.ID]; ok && a.Status == "active" && a.Schedulable {
			if used, reset, ok := weeklyWindow(a); ok && reset.After(now) {
				entry.Windows = append(entry.Windows, UsageExportWindow{
					ID: "7d", Kind: "weekly", Label: "7-day",
					// Neither value is rounded: readers compare them with exact
					// thresholds, which rounding could move them across.
					UsedPercent: math.Min(math.Max(used, 0), 100),
					ResetsAt:    reset.UTC().Format(time.RFC3339Nano),
				})
			}
		}
		out.Accounts = append(out.Accounts, entry)
	}
	return out
}

// weeklyWindow reads the 7-day used percent and reset sub2api stores in extra:
// a 0-1 utilization and Unix seconds for Anthropic, a 0-100 percent and an
// RFC 3339 time for OpenAI. ok is false when either value is missing or does
// not parse.
func weeklyWindow(a APIAccount) (used float64, reset time.Time, ok bool) {
	switch a.Platform {
	case "anthropic":
		u, okU := toFloat(a.Extra["passive_usage_7d_utilization"])
		r, okR := toFloat(a.Extra["passive_usage_7d_reset"])
		if !okU || !okR || !finite(u) || !finite(r) || r <= 0 {
			return 0, time.Time{}, false
		}
		sec, frac := math.Modf(r)
		return u * 100, time.Unix(int64(sec), int64(math.Round(frac*1e9))), true
	case "openai":
		u, okU := toFloat(a.Extra["codex_7d_used_percent"])
		s, okS := a.Extra["codex_7d_reset_at"].(string)
		if !okU || !okS || !finite(u) {
			return 0, time.Time{}, false
		}
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return 0, time.Time{}, false
		}
		return u, t, true
	}
	return 0, time.Time{}, false
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// WriteUsageExport writes the export atomically: a temporary file in the same
// directory, mode 0644, renamed over path. On failure path is left as it was.
func WriteUsageExport(path string, e UsageExport) (err error) {
	raw, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	if _, err = f.Write(append(raw, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Chmod(0o644); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// exportUsage lists every account and writes the export for the configured
// ones, keeping only windows that have not reset by clock's time after the
// listing: the run before it can take minutes. Errors carry no account names and no text from sub2api's responses:
// a failed listing reports the page and its HTTP status and code, or an error
// category.
func exportUsage(cfg *Config, client *AdminClient, stateDir string, clock func() time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), exportTimeout)
	defer cancel()
	path := cfg.Export.ResolvedPath(stateDir)
	if err := checkExportPath(path, stateDir); err != nil {
		return err
	}
	accounts, err := client.ListAllAccounts(ctx)
	if err != nil {
		return fmt.Errorf("list accounts: %w", err)
	}
	now := clock()
	out := BuildUsageExport(accounts, *cfg.Export, now)
	if cfg.report != nil {
		enrich(&out, cfg, accounts, now)
	}
	return WriteUsageExport(path, out)
}

// checkExportPath refuses an export path that names one of the files a run
// keeps in stateDir. The export replaces its target by renaming onto that
// directory entry, so it collides when the target's directory is the state
// directory, however spelled, and its name is one of those files. Names are
// compared without case, for case-insensitive file systems.
func checkExportPath(path, stateDir string) error {
	for _, own := range []string{stateFile, stateFile + ".tmp", decisionsFile} {
		if strings.EqualFold(filepath.Base(path), own) && sameDir(filepath.Dir(path), stateDir) {
			return fmt.Errorf("export path %s is the scheduler's own %s", path, own)
		}
	}
	return nil
}

// sameDir reports whether a and b name the same directory: the same absolute
// path, or, when both exist, the same directory reached another way, such as
// through a symlink.
func sameDir(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA == nil && errB == nil && absA == absB {
		return true
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}
