package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"
)

// version is overridden at release time via -ldflags "-X main.version=...".
var version = "0.6.1"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "signals":
		if err := signalCommand(); err != nil {
			fmt.Fprintln(os.Stderr, "signals:", err)
			os.Exit(1)
		}
	case "version":
		fmt.Println("sub2api-quota-scheduler " + version)
	case "run", "plan":
		if err := command(os.Args[1], os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	case "relay-sync":
		if err := relaySyncCommand(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "       sub2api-quota-scheduler signals (requires STATE_DIRECTORY and RUNTIME_DIRECTORY)")
	fmt.Fprintln(os.Stderr, "usage: sub2api-quota-scheduler run|plan --config <path> [--state-dir <dir>] [--now RFC3339]")
	fmt.Fprintln(os.Stderr, "       sub2api-quota-scheduler relay-sync --config <path> [--state-dir <dir>]")
	fmt.Fprintln(os.Stderr, "       sub2api-quota-scheduler version")
}

func command(name string, args []string) error {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	configPath := fs.String("config", "/etc/sub2api-quota-scheduler/config.json", "config file")
	stateDir := fs.String("state-dir", os.Getenv("STATE_DIRECTORY"), "state directory (defaults to $STATE_DIRECTORY)")
	nowFlag := fs.String("now", "", "override current time (RFC3339) for planning")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := LoadConfig(*configPath)
	if err != nil {
		return err
	}
	key := os.Getenv(cfg.AdminKeyEnv)
	if key == "" {
		return fmt.Errorf("environment variable %s is empty", cfg.AdminKeyEnv)
	}
	if *stateDir == "" {
		return errors.New("state directory required (--state-dir or $STATE_DIRECTORY)")
	}
	start := time.Now()
	now := start
	if *nowFlag != "" {
		if now, err = time.Parse(time.RFC3339, *nowFlag); err != nil {
			return err
		}
	}
	// The export reads the time again after its listing; this clock advances
	// from now, the overridden time included, as the wall clock does.
	clock := func() time.Time { return now.Add(time.Since(start)) }
	refreshKeys := map[int64]string{}
	for _, a := range cfg.Accounts {
		if a.RefreshKeyEnv != "" {
			refreshKeys[a.ID] = os.Getenv(a.RefreshKeyEnv)
		}
	}
	// Probes stream a real upstream completion, so allow more than the
	// loopback reads and writes need.
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	d, err := runGroups(ctx, name, cfg, NewAdminClient(cfg.BaseURL, key), refreshKeys, *stateDir, now, clock)
	if err != nil {
		return err
	}
	var result any = d
	if len(d) == 1 {
		result = d[0]
	}
	out, _ := json.Marshal(result)
	fmt.Println(string(out))
	return nil
}

// runCommand performs one run or plan at now. For a run with an export block
// that succeeded it then writes the usage export, judging windows at clock's
// time once the accounts are listed; a failed run leaves the previous export
// in place. An export failure is reported to stderr and changes neither the
// decision nor the returned error.
func runCommand(ctx context.Context, name string, cfg *Config, client *AdminClient, refreshKeys map[int64]string, stateDir string, now time.Time, clock func() time.Time, stderr io.Writer) (Decision, error) {
	write := name == "run" && cfg.Mode == "apply"
	d, err := runOnce(ctx, cfg, client, refreshKeys, stateDir, write, now)
	if err == nil && name == "run" && cfg.Export != nil {
		if xerr := exportUsage(cfg, client, stateDir, clock); xerr != nil {
			fmt.Fprintln(stderr, "export:", xerr)
		}
	}
	return d, err
}

// runOnce fetches, refreshes stale samples, evaluates, optionally applies, and
// persists one decision. refreshKeys maps account ids to the values of their
// refresh_key_env variables.
func runOnce(ctx context.Context, cfg *Config, client *AdminClient, refreshKeys map[int64]string, stateDir string, write bool, now time.Time) (Decision, error) {
	prev, err := LoadState(stateDir)
	if err != nil {
		return Decision{}, fmt.Errorf("load state: %w", err)
	}
	accounts, err := client.ListGroupAccounts(ctx, cfg.GroupID)
	if err != nil {
		return Decision{}, fmt.Errorf("list accounts: %w", err)
	}
	group, err := client.GetGroup(ctx, cfg.GroupID)
	if err != nil {
		return Decision{}, fmt.Errorf("get group: %w", err)
	}
	snaps := SnapshotsFromAPI(cfg, accounts, now)
	// Abort before sending anything: a run that fails later saves no state,
	// so a sent refresh would go unrecorded and repeat every run.
	if err := checkLiveAccounts(cfg, snaps); err != nil {
		return Decision{}, err
	}
	hasKey := map[int64]bool{}
	for id, k := range refreshKeys {
		hasKey[id] = k != ""
	}
	refreshes, warnings := planRefreshes(cfg, snaps, prev, hasKey, now)
	if write && len(refreshes) > 0 {
		var sendWarnings []string
		accounts, sendWarnings = sendRefreshes(ctx, cfg, client, refreshKeys, refreshes, accounts, &prev, now)
		warnings = append(warnings, sendWarnings...)
		snaps = SnapshotsFromAPI(cfg, accounts, now)
	} else if !write {
		for i := range refreshes {
			refreshes[i].Result = fmt.Sprintf("not sent: dry run (mode=%s)", cfg.Mode)
		}
	}
	// prev now carries this run's refresh attempts; Evaluate clones it into
	// the state that is saved.
	d, err := Evaluate(cfg, snaps, GroupRouting{Routing: group.ModelRouting, Enabled: group.ModelRoutingEnabled}, prev, now)
	if err != nil {
		return Decision{}, err
	}
	d.Refreshes = refreshes
	if len(warnings) > 0 {
		d.Warnings = append(warnings, d.Warnings...)
	}
	if write {
		if errs := Apply(ctx, client, &d, now); len(errs) > 0 {
			for _, e := range errs {
				d.Warnings = append(d.Warnings, "apply: "+e.Error())
			}
		}
	} else if len(d.Actions) > 0 {
		d.Warnings = append(d.Warnings, fmt.Sprintf("dry run (mode=%s): actions not applied", cfg.Mode))
	}
	d.State.LastRun = now.UTC().Format(time.RFC3339)
	// State first: a probe that was sent must stay on record even if the
	// append-only decision log cannot be written.
	if err := SaveState(stateDir, d.State); err != nil {
		return d, fmt.Errorf("save state: %w", err)
	}
	logDir := cfg.logDir
	if logDir == "" {
		logDir = stateDir
	}
	if err := AppendDecision(logDir, d); err != nil {
		return d, fmt.Errorf("append decision: %w", err)
	}
	return d, nil
}

// probeTimeout bounds one probe independently of the run context, because a
// streamed completion can outlast the loopback reads and writes.
const probeTimeout = 60 * time.Second

// refreshReserve is the run time refreshes leave for the second listing and
// Apply. Refreshes run before Apply, so without it a few slow ones could
// expire the run context and fail every admin write, reserve releases
// included.
const refreshReserve = 60 * time.Second

// Apply executes the decision's actions in order and collects errors. Probe
// attempts are recorded in the state (success or failure) so the cooldown and
// the estimated window follow what was actually sent.
func Apply(ctx context.Context, c *AdminClient, d *Decision, now time.Time) []error {
	var errs []error
	for i := range d.Actions {
		a := &d.Actions[i]
		var err error
		switch a.Type {
		case "set_priority":
			err = c.SetPriority(ctx, a.AccountID, a.To)
		case "set_schedulable":
			err = c.SetSchedulable(ctx, a.AccountID, a.Value)
		case "set_routing":
			err = c.SetRouting(ctx, d.GroupID, a.Routing, a.Enabled)
		case "probe":
			if ctx.Err() != nil {
				// Nothing was sent; leave no record so the cooldown does not start.
				err = fmt.Errorf("probe account %d skipped: %w", a.AccountID, ctx.Err())
				a.Result = "skipped: " + ctx.Err().Error()
				break
			}
			pctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
			err = c.ProbeAccount(pctx, a.AccountID, a.Model)
			cancel()
			if d.State.Probes == nil {
				d.State.Probes = map[int64]ProbeRecord{}
			}
			rec := ProbeRecord{At: now.Unix(), OK: err == nil}
			for _, ad := range d.Accounts {
				if ad.ID == a.AccountID && ad.Win7d.State == WindowIdle {
					rec.BaselineReset = ad.Win7d.Reset.Unix()
					if !ad.Win7d.SampledAt.IsZero() {
						rec.BaselineSampledAt = ad.Win7d.SampledAt.Unix()
					}
				}
			}
			d.State.Probes[a.AccountID] = rec
			if err == nil {
				est, _ := EstimatedWindow(now, now)
				a.Result = "sent; window estimated to reset at " + est.Reset.Format(time.RFC3339)
			} else {
				a.Result = "failed: " + err.Error()
			}
		default:
			err = fmt.Errorf("unknown action %q", a.Type)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// sendRefreshes sends each planned refresh with its own timeout, as Apply does
// for probes, but ends it early enough to leave refreshReserve of the run
// context, and records every request that went out in st.Refreshes, success
// or failure, so the cooldown follows what was actually sent. When anything
// went out it lists the accounts again and returns that listing, so the run
// ranks on the samples the refreshes produced; otherwise, or when the second
// listing fails or lacks a policy account, it returns accounts unchanged.
// Results and warnings never carry a key.
func sendRefreshes(ctx context.Context, cfg *Config, c *AdminClient, keys map[int64]string, refreshes []Action, accounts []APIAccount, st *State, now time.Time) ([]APIAccount, []string) {
	var warnings []string
	delivered := map[int64]bool{}
	sent := 0
	for i := range refreshes {
		r := &refreshes[i]
		if ctx.Err() != nil {
			// Nothing was sent; leave no record so the cooldown does not start.
			r.Result = "skipped: " + ctx.Err().Error()
			warnings = append(warnings, fmt.Sprintf("refresh account %d skipped: %v", r.AccountID, ctx.Err()))
			continue
		}
		deadline := time.Now().Add(probeTimeout)
		if runEnd, ok := ctx.Deadline(); ok && runEnd.Add(-refreshReserve).Before(deadline) {
			deadline = runEnd.Add(-refreshReserve)
		}
		if time.Until(deadline) <= 0 {
			r.Result = "skipped: run time left is reserved for the admin writes"
			warnings = append(warnings, fmt.Sprintf("refresh account %d skipped: less than %s of run time left", r.AccountID, refreshReserve))
			continue
		}
		rctx, cancel := context.WithDeadline(context.Background(), deadline)
		err := c.SendRefresh(rctx, keys[r.AccountID], r.Model)
		cancel()
		if st.Refreshes == nil {
			st.Refreshes = map[int64]int64{}
		}
		st.Refreshes[r.AccountID] = now.Unix()
		sent++
		if err != nil {
			r.Result = "failed: " + err.Error()
			warnings = append(warnings, fmt.Sprintf("refresh account %d: %v", r.AccountID, err))
			continue
		}
		delivered[r.AccountID] = true
	}
	if sent == 0 {
		return accounts, warnings
	}
	after, err := c.ListGroupAccounts(ctx, cfg.GroupID)
	if err == nil {
		// Evaluate rejects such a listing, and the run would then end before
		// saving the attempts just recorded.
		err = checkLiveAccounts(cfg, SnapshotsFromAPI(cfg, after, now))
	}
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("list accounts after refresh: %v; ranking on the earlier listing", err))
		for i := range refreshes {
			if delivered[refreshes[i].AccountID] {
				refreshes[i].Result = "sent; sample not checked: listing the accounts again failed"
			}
		}
		return accounts, warnings
	}
	before := map[int64]APIAccount{}
	for _, a := range accounts {
		before[a.ID] = a
	}
	sampled := map[int64]bool{}
	for _, a := range after {
		sampled[a.ID] = sampledAgain(before[a.ID], a)
	}
	wins := map[int64]Window{}
	for _, s := range SnapshotsFromAPI(cfg, after, now) {
		wins[s.Policy.ID] = s.Win7d
	}
	for i := range refreshes {
		r := &refreshes[i]
		if !delivered[r.AccountID] {
			continue
		}
		w := wins[r.AccountID]
		switch {
		case !sampled[r.AccountID]:
			r.Result = "sent; sub2api recorded no new sample"
			warnings = append(warnings, fmt.Sprintf("refresh account %d: sub2api recorded no new sample; check that the key's group binds this account alone", r.AccountID))
		case w.State == WindowKnown:
			r.Result = fmt.Sprintf("sent; sampled 7d %.1f%% reset %s", w.UsedPercent, w.Reset.Format(time.RFC3339))
		default:
			r.Result = fmt.Sprintf("sent; new sample shows a 7d window that is %s", w.State)
		}
	}
	return after, warnings
}

// sampledAgain reports whether after carries a newer passive sample than
// before. sub2api writes passive_usage_sampled_at in whole seconds, so a sample
// taken within the second of the previous one shows only in the 7d fields.
func sampledAgain(before, after APIAccount) bool {
	b := parseSampledAt(before.Extra["passive_usage_sampled_at"])
	a := parseSampledAt(after.Extra["passive_usage_sampled_at"])
	if !a.Equal(b) {
		return a.After(b)
	}
	for _, k := range []string{"passive_usage_7d_utilization", "passive_usage_7d_reset"} {
		if fmt.Sprint(before.Extra[k]) != fmt.Sprint(after.Extra[k]) {
			return true
		}
	}
	return false
}
