# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/).

## [Unreleased]

- Add per-group `rate_limit_grace_minutes`: a sub2api rate limit that ends
  within it no longer moves the account to the unhealthy tier (default 0,
  unchanged).
- A relay-sync health verdict older than 45 minutes is ignored instead of
  marking the relay `relay_down`: a stopped sync no longer demotes a relay
  that still serves. The relay is judged by its own sub2api signals.

## [0.6.1] - 2026-12-15

- Fetch public reset signals in a separate credential-free unit for
  installations with a loopback-only scheduler.

## [0.6.0] - 2026-12-15

- Add independent group policies and demote exhausted or unhealthy accounts.
- Add read-only Codex credit snapshots, reset forecasts, explicit relay links
  and a backward-compatible usage export with pool and credit events.
- Add an optional local PostgreSQL adapter for error spikes, audit ownership,
  demand and reversible daily caps on explicitly configured external keys.

## [0.5.1] - 2026-12-04

### Added

- `deploy/sub2api-quota-scheduler.logrotate`: every run appends a line to
  `decisions.jsonl` and nothing trimmed it. The file rotates
  `/var/lib/sub2api-quota-scheduler/decisions.jsonl` weekly and keeps 12
  rotated files, all but the newest gzip-compressed (with Debian's default
  `logrotate.conf`, `decisions.jsonl.1`, `decisions.jsonl.2.gz`, ...). The
  scheduler reopens the file on every run, so a rename is enough; `nocreate`
  overrides a global `create`, so the next run creates the file as the
  service's dynamic user with mode 0600, and `delaycompress` lets a run that
  opened the file just before the rename finish its line. logrotate only
  records the file the first time it finds it, after a run has written it,
  and the first rotation comes within about a week after that.

### Changed

- `install.sh` installs the staged logrotate file as
  `/etc/logrotate.d/sub2api-quota-scheduler`, mode 0644. Like `config.json`,
  an existing copy is kept, so a retention edit survives upgrades; the
  installer notes when that copy differs from the staged one, and when the
  host has no `/etc/logrotate.d`, that the decision log will not be rotated.
- Release assets include `sub2api-quota-scheduler.logrotate`.

## [0.5.0] - 2026-12-03

### Added

- Optional `export` block: after each `run` that succeeds (shadow or apply,
  never `plan`), write a T3 Code HTTP usage-source document for the listed
  accounts, Claude and OpenAI alike. The accounts come from a listing of every
  sub2api account (`GET /api/v1/admin/accounts` without a group filter, all
  pages; a malformed page fails the export). Each becomes `sub2api-<id>` with
  the configured label and T3 provider instance and one `7d` weekly window; an
  account that is not active and schedulable, lacks usage or reset, or has no
  future reset gets no window. sub2api account names are never written. The
  file is replaced atomically; a run that fails leaves the previous file in
  place. A path naming the scheduler's own state or decision log is refused. A
  failed export prints `export: <error>` to stderr, without any text from
  sub2api's responses, and leaves the previous file and the run's decision,
  writes and exit status unchanged. Without an `export` block a run behaves
  exactly as in 0.4.3.

## [0.4.3] - 2026-10-11

### Added

- Per-account `refresh_key_env`: the environment variable holding a sub2api
  API key whose group binds that account alone. When such an account is
  active and schedulable and its 7d window has ended or was never sampled,
  apply mode sends one `max_tokens: 1` message with `probe_model` to
  `POST /v1/messages` with that key before evaluating, lists the accounts
  again, and ranks on the fresh sample in the same run. Attempts are spaced
  by one hour and capped at three per run; failures are warnings; `plan` and
  `shadow` never send. The decision log lists them under `refreshes`, and the
  state file keeps the last attempt per account. These accounts are never
  probed through the test endpoint and never get an estimated window.

### Fixed

- A `setup-token` subscription also used outside sub2api, such as the
  operator's own, could stay `idle` behind the base order indefinitely. Once
  its recorded reset passed it had no deadline, ranked last, got no traffic,
  and so never got the sample that would show its live window: sub2api
  samples these accounts only from gateway responses, and the test endpoint
  the probe uses does not sample. With `refresh_key_env` set, the scheduler
  now produces that sample itself.

## [0.4.2] - 2026-09-09

### Added

- `relay-sync` subcommand and optional systemd units. It reads a 7d window from
  an upstream sub2api instance's admin API and merges it onto a local relay
  account, so a relay whose quota sub2api cannot see can be ranked like a
  subscription. One-way and additive: it never writes to the upstream, writes
  nothing at all on any failure, reads the local write back to confirm it
  landed, and refuses to run unless the target account is declared
  `subscription` with `window_max_age_hours` and `probe_exempt` — the three
  settings without which the scheduler would ignore or over-trust the window.
  An upstream with nothing fresh to copy exits 0 rather than failing the timer.

### Fixed

- `window_max_age_hours` only demoted the account in the ranking. Reserve
  enforcement, drain selection and probe planning all re-read the account map
  and still saw the frozen window, so a stale sample could still install
  routing or send a probe. The discard now reaches every stage, and an account
  whose window this run discarded is never probed.
- A 7d sample dated in the future never aged out, leaving the account
  permanently fresh; anything past five minutes of clock drift is now treated
  as unusable.

## [0.4.1] - 2026-09-09

### Added

- Per-account `window_max_age_hours`. When set, a 7d sample older than that,
  or one with no sample time, is treated as no window at all and logged as a
  warning, so the account falls back to the base order. Unset by default,
  which is correct for windows sub2api samples itself: those only change when
  the account serves a request, and that request resamples them. Set it for
  windows written by an external sync, so a stalled sync degrades to no data
  instead of to numbers that stopped moving.

## [0.4.0] - 2026-09-09

### Added

- A highest-priority tier for active, schedulable subscriptions whose 7d
  window resets within five hours and still has usable quota. Earlier reset
  wins, then greater headroom, without pressure hysteresis or a minimum
  unused percentage. Decisions expose `final_window` and explain promotion.

### Changed

- Starting a drain now requires at least `min_urgent_headroom_percent` of
  headroom, so a nearly exhausted account cannot move every live sticky
  session for a few remaining percent. A drain the scheduler already owns is
  unaffected and still runs to the account's ceiling.

### Fixed

- Unreserved accounts now use 100% capacity for ranking and drain selection;
  the default 95% reserve applies only to `enforce_ceiling` accounts. Explicit
  personal 7d/Fable reserves remain effective in the final five hours.
- Expired deadlines cannot enter urgency or drain selection, and inactive
  accounts cannot become drain targets.

## [0.3.1] - 2026-09-06

### Fixed

- The probe client now drains the test stream to EOF after `test_complete`.
  Hanging up on the first completion event cancelled sub2api's request
  context before its post-test account recovery ran (logged upstream as
  `context canceled`), so the documented rate-limit cleanup never happened.

## [0.3.0] - 2026-09-06

### Added

- Optional **idle window restart** (`restart_idle_windows`, default off):
  Anthropic anchors the 7-day window to the first message, so an account
  whose reset passed without traffic has no new window and, sitting behind
  the relay in the base order, never gets one. The scheduler now sends one
  probe message through sub2api's account test endpoint (`probe_model`,
  default `claude-haiku-4-5-20251001`) to such accounts, at most once per
  `probe_cooldown_hours` (default 6) and three per run, and treats the window
  as `estimated` (probe time plus seven days, rounded up to the hour) until
  sub2api samples anything newer. Accounts can opt out with `probe_exempt`;
  turning the feature off also drops every estimate.
- `probe` actions with `model` and `result` in the decision log; `probes` in
  the state file.

### Changed

- A passive 7-day reset in the past is now `idle` (full quota, no deadline)
  instead of `rolled`; the whole-week extrapolation is gone, so an idle
  account can no longer be promoted for a deadline that does not exist.
  Idle windows still release scheduler-imposed reserves.
- `HoursToReset` is `+Inf` for windows without a deadline; the decision log
  emits `hours_to_reset: null` and the full ceiling as `headroom_percent`
  for them.
- Run timeout raised from 90 s to 180 s; each probe has its own 60 s timeout.
- The state file is saved before the decision log is appended.

### Fixed

- Passive utilization is always a 0-1 fraction; values above 1 (an account
  over its limit, e.g. `1.03`) were misread as percents.

## [0.2.0] - 2026-09-05

### Added

- Optional **drain mode** (`drain_hours`, default off): when a non-exempt
  subscription's 7-day window resets within that many hours, the scheduler
  installs a group routing rule (`drain_model_pattern`, default `claude-*`)
  pointing at that account alone. sub2api evaluates routing before sticky
  sessions, so existing sessions move onto the draining account as well; when
  it is rate-limited sub2api falls back to normal priority selection and the
  routing pulls traffic back once it recovers. Accounts with `enforce_ceiling`
  or `drain_exempt` are never drained. The rule is removed at the reset.
- `drain_account_id` in the decision log; `routing_owned`, `drain_account_id`,
  `drain_until` in the state file.

### Changed

- Reserve and drain routing are reconciled as one routing map owned by the
  scheduler. Routing the scheduler did not write is still left untouched.

## [0.1.1] - 2026-09-04

### Changed

- Renamed the project from `sub2cc-quota-scheduler` to
  `sub2api-quota-scheduler`. The binary, systemd units, module path, and
  default paths follow the new name:
  `/opt/sub2api-quota-scheduler`, `/etc/sub2api-quota-scheduler`,
  `/var/lib/sub2api-quota-scheduler`, and the environment variable
  `SUB2API_QUOTA_SCHEDULER_ADMIN_KEY`.
- Dry-run warnings now name the configured mode; the version string is set
  at build time.

### Migration from 0.1.0

Run `deploy/migrate-from-0.1.0.sh` as root from a staging directory that also
holds the new binary, both unit files, and `install.sh`. It stops the old
timer, backs up `/etc/sub2cc-scheduler`, the state under
`/var/lib/private/sub2cc-scheduler` (systemd `DynamicUser` keeps the real
directory there; `/var/lib/sub2cc-scheduler` is only a symlink), and the old
unit files to `/root/sub2cc-quota-scheduler-backup`; renames the env key and
`admin_key_env`; moves the state; installs 0.1.1; runs a `plan` against live
data; and only then removes the old units and `/opt/sub2cc-scheduler` and
enables the new timer.

## [0.1.0] - 2026-09-04

### Added

- Urgent-tier ordering by expiring 7-day capacity with hysteresis.
- Per-account reserve: hard cut on the account-wide 7-day window and a
  Fable-only cut through group model routing.
- Shadow and apply modes, `plan --now` previews, JSON decision log.
- systemd service and timer, install script, cross-compile script.
- Tested against sub2api v0.2.0.
