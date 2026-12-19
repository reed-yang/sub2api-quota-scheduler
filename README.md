# sub2api-quota-scheduler

[![CI](https://github.com/reed-yang/sub2api-quota-scheduler/actions/workflows/ci.yml/badge.svg)](https://github.com/reed-yang/sub2api-quota-scheduler/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/reed-yang/sub2api-quota-scheduler)](https://github.com/reed-yang/sub2api-quota-scheduler/releases)
[![Go](https://img.shields.io/badge/go-1.22%2B-00ADD8?logo=go)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-green.svg)](LICENSE)
[![sub2api](https://img.shields.io/badge/tested%20with-sub2api%20v0.2.0-blue)](https://github.com/Wei-Shaw/sub2api)

**Spend expiring Claude 7-day quota first.** A sidecar for
[sub2api](https://github.com/Wei-Shaw/sub2api) that reorders the accounts of
a group by *reset countdown and unused capacity*, and keeps a private reserve
on one account, using nothing but the sub2api admin API.

[中文说明](README.zh-CN.md)

- Single static Go binary, standard library only, ~6 MB, ~3 MB RSS, ~30 ms per run.
- Runs from a systemd timer next to sub2api; nothing to install on the host.
- Shadow mode by default: it tells you what it *would* change until you flip it.
- Never moves an existing sticky session by reordering; only the optional
  hard reserve can.
- Zero changes to sub2api, its database, or its service. Disable the timer
  and everything is back to ordinary sub2api behavior.

## Status

Young project: running in apply mode on a five-account Claude group since
2026-09-04, so expect rough edges and please report them. Tested against
sub2api **v0.2.0**; the admin endpoints it relies on are listed under
[Compatibility](#compatibility). This is an independent community project
and is not affiliated with the sub2api maintainers.

## The problem

Claude subscriptions (Max, Team, and similar) meter usage in a **7-day
window** that resets at a fixed time. Unused capacity at reset is simply lost.
When you pool several subscriptions behind sub2api, the useful question is not
"which account is preferred" but "which account's unused capacity is about to
vanish".

sub2api v0.2.0 cannot answer that on its own:

| What sub2api does | Consequence |
| --- | --- |
| New sessions pick the lowest **static priority**, then load, then LRU | The 7-day reset time is never a selection key |
| `prefer_soonest_reset` compares the **5-hour** window only | Weekly capacity still expires unused |
| It records the Anthropic `7d` / `7d_oi` headers per account | The data exists but nothing schedules on it |
| Its threshold pauses an account above one percentage | One number for all windows and all accounts; no per-account reserve |
| Sticky sessions (1 h, refreshed on use) outrank priority | Good: running sessions must not hop and lose their prompt cache |

The upstream request for reset-aware scheduling,
[Wei-Shaw/sub2api#5583](https://github.com/Wei-Shaw/sub2api/issues/5583), is
open; related asks are
[#979](https://github.com/Wei-Shaw/sub2api/issues/979) and
[#5681](https://github.com/Wei-Shaw/sub2api/issues/5681). Forking sub2api
means rebuilding and re-patching on every upstream release, and sub2api ships
several releases a week. This project takes the sidecar route instead: use the
data sub2api already collects and the admin API it already exposes.

Two concrete needs drove the design:

1. **Do not waste expiring capacity.** An account that resets in a day with
   70% unused should receive new sessions before an account that resets next
   week, even if the operator's normal preference says otherwise.
2. **Keep a private reserve.** One subscription is also used for the owner's
   own chat. Gateway traffic must never push it past a chosen level, with a
   separate, higher level for models that have their own sub-window (the
   Anthropic `7d_oi` window used by Fable-class models).

## How it works

Every run (default: every five minutes):

1. **Fetch** the group's accounts and model routing through the admin API.
   Abort without writing if any configured account is missing or not in the
   group.
2. **Normalize** each subscription's 7-day windows from the passive usage
   fields sub2api stores in `extra`:
   - `known`: utilization plus a future reset timestamp.
   - `idle`: the recorded reset is in the past and nothing has been sampled
     since. Anthropic anchors the 7-day window to the first message, so no
     new window exists yet: the account has its full quota, no deadline, and
     stays in the base order. The scheduler never extrapolates a reset.
   - `estimated`: the scheduler's own probe started the window (see step 7)
     and no sample has arrived yet; reset is probe time plus seven days,
     rounded up to the hour.
   - `unknown`: fields missing (sub2api clears them at each new 5-hour window
     until the next response is sampled); the account falls back to the base
     order and never triggers a reserve action.
3. **Rank the final-window tier first**: active, schedulable subscriptions
   with positive 7d headroom and a reset within the next **five hours** go
   ahead of every other account, even with less than 5% left. Earlier reset
   wins, then greater headroom, then base order. This tier is independent of
   lookahead, minimum urgent headroom, and hysteresis. Unreserved accounts
   use their full 100% capacity; only `enforce_ceiling` accounts use reserve
   ceilings. A full Fable sub-window does not disqualify the remaining 7d
   capacity for Opus and other models.
   **Then rank the urgent tier**: subscriptions whose reset is within
   `lookahead_hours` and whose headroom below their ceiling is at least
   `min_urgent_headroom_percent`, ordered by
   `pressure = headroom / hours_to_reset`. Two urgent accounts keep their
   previous relative order unless the higher pressure exceeds the lower by
   more than `hysteresis_ratio`, so the order does not flap.
4. **Write priorities**: final-window tier, urgent tier, then everyone else in the
   configured base order, as priorities `1..N`.
   An account with `window_max_age_hours` set is checked first: if its 7d
   sample is older than that, or carries no sample time, the scheduler logs a
   warning and ranks the account as if it had no window at all. Leave it unset
   for windows sub2api samples itself — those cannot go stale, because they
   only change when the account serves a request, which resamples them. Set it
   when something outside the scheduler writes the window, so a stalled writer
   degrades the account to the base order instead of leaving it ranked on
   numbers that stopped moving. Only accounts whose live
   priority differs are written, with a body containing nothing but
   `priority`.
5. **Enforce reserves** for accounts marked `enforce_ceiling`:
   - 7-day usage at or above `ceiling_percent`: set the account unschedulable
     until its window resets, then re-enable it. The scheduler remembers that
     it disabled the account and never re-enables one an operator disabled by
     hand.
   - Fable (`7d_oi`) usage at or above `fable_ceiling_percent`: install a
     group routing rule that sends `fable_model_pattern` to the other
     configured accounts, and remove it after the reset. Routing the
     scheduler did not write is left alone with a warning.
6. **Drain mode** (optional, `drain_hours`): when a non-exempt subscription
   resets within that many hours, install a group routing rule
   (`drain_model_pattern`, default `claude-*`) that points at that account
   alone. sub2api checks routing before sticky sessions, so *existing*
   sessions move onto the draining account too; if it gets rate-limited,
   sub2api falls back to normal priority selection, and the routing pulls
   traffic back as soon as it recovers. Each switch costs one prompt-cache
   miss, and relays are bypassed while draining. Accounts with
   `enforce_ceiling` or `drain_exempt` are never drained. Starting a drain
   requires at least `min_urgent_headroom_percent` left, so a nearly exhausted
   account cannot move every live session for a few percent; once the
   scheduler owns a drain it keeps it until that account reaches its ceiling,
   which for unreserved accounts is 100%.
7. **Restart idle windows** (optional, `restart_idle_windows`): an `idle`
   subscription that is active, schedulable, and not `probe_exempt` gets one
   probe through sub2api's account test endpoint: a single "hi" message with
   `probe_model` (default `claude-haiku-4-5-20251001`). That is enough for
   Anthropic to open the next 7-day window, so the account can become urgent
   again a week later instead of sitting idle behind the relay forever. The
   test endpoint does not sample usage headers, so the scheduler records the
   probe (with the ended window it saw) in its state file and treats the
   window as `estimated` (probe time plus seven days, rounded up to the hour)
   until sub2api samples anything newer: a live window or a later ended one
   both retire the estimate. Accounts with no 7-day sample at all are probed
   the same way. Eligibility: active status, schedulable or being re-enabled
   by this run's reserve release, not `probe_exempt`. Attempts are spaced by
   `probe_cooldown_hours`, failures are recorded and retried after the
   cooldown, and a run sends at most three probes, each with its own 60 s
   timeout. Probes run last and never change the current run's order.

   **Refresh accounts used outside sub2api** (per account, `refresh_key_env`,
   independent of `restart_idle_windows`): a `setup-token` subscription its
   owner also uses directly keeps a window that runs and resets unseen.
   sub2api samples such an account only from gateway responses, and the test
   endpoint does not sample, so once the recorded reset passes the account
   reads as `idle`, ranks last, gets no traffic, and never gets a new sample.
   For an account with `refresh_key_env`, right after the fetch, an `idle` or
   never-sampled window on an active, schedulable account gets one
   `max_tokens: 1` message with `probe_model` through `POST /v1/messages`,
   sent with the API key in that environment variable; the scheduler then
   lists the accounts again and ranks on the fresh sample in the same run.
   Attempts are spaced by one hour, at most three per run, each with its own
   60 s timeout; failures are warnings and retry after the hour; `plan` and
   `shadow` never send. The decision lists them under `refreshes`, apart from
   `actions`. Such an account is never probed and never gets an estimated
   window, since the estimate assumes nobody else uses the account.
   One-time setup in sub2api: create a group that binds only this account and
   is not restricted to Claude Code clients, create an API key for that group,
   and add it to `/etc/sub2api-quota-scheduler/env` under the configured name
   (for example `SUB2API_QUOTA_SCHEDULER_REFRESH_KEY_1=sk-...`). The group
   must be dedicated: sub2api picks an account inside a group by global
   priority, so a key for a shared group reaches whichever account ranks
   first.
8. **Log** one JSON decision line to stdout and `decisions.jsonl`, and persist
   a small state file.

Everything except the reserve and drain mode is soft: it only changes where
**new** sessions land. sub2api's sticky-session logic keeps existing sessions on their account,
and its own rate-limit and threshold handling still applies on top.

The ranking has no separate home: the scheduler writes it into each
configured account's global `priority` field, the same field the sub2api
admin UI shows in its account list and that sub2api uses to pick an account
for a new session. What the UI shows for a configured account is therefore
the scheduler's latest ranking, and it moves week to week as the account
enters the urgent tier before a reset and returns to the base order after
one. A manual edit to a configured account's priority is overwritten on the
next run; accounts not listed in `accounts[]` are never touched. Each change
is logged as a `set_priority` action with its `reason` in `decisions.jsonl`,
next to the full `target_order`; `state.json` keeps the previous run's order
as `last_order`.

### Opus subagents and sticky sessions

Changing models does not necessarily create a new sticky session. sub2api
extracts the session ID from `metadata.user_id`; the binding is scoped to the
group and session, not the model or subagent ID. If an Opus subagent shares
its Fable parent's session ID, an eligible sticky account wins over account
priority. A different session ID without an existing binding uses normal
selection, including priority.

Model routing can override that binding when the bound account is outside
the routed candidate list. To direct Opus traffic to expiring capacity,
existing drain mode can be configured with `drain_hours: 5` and
`drain_model_pattern: "claude-opus-*"`. This also affects existing Opus
sessions. Routing with multiple candidates still honors a sticky account
inside that list, so merely listing the expiring account first does not
force a switch. When routed accounts are unavailable, sub2api falls back.

Fable-only exhaustion (`7d_oi`) must be handled as a model-level limit by
sub2api for other models to remain available. An account-wide disable or
shared 5h/7d limit still blocks Opus. The scheduler does not override those
limits. Routing can update the shared sticky binding, so an Opus-only rule
does not guarantee the parent's next Fable request stays on its old account.
Avoid overlapping wildcard routing rules: the inspected sub2api matcher
does not guarantee that the more specific wildcard wins.

### Worked example

Five accounts, base order `relay > sub-a > sub-b > team-plan > personal-max`,
`personal-max` reserved at 60%:

| Account | 7d used | Resets in | Headroom | Pressure | Result |
| --- | ---: | ---: | ---: | ---: | --- |
| team-plan | 25% | 21 h | 75 | 3.57 | urgent, priority 1 |
| personal-max | 35% | 72 h | 25 | 0.35 | urgent, priority 2 |
| relay | n/a | n/a | | | base, priority 3 |
| sub-a | 24% | 159 h | | | base, priority 4 |
| sub-b | 33% | 123 h | | | base, priority 5 |

When `team-plan` resets, it drops out of the urgent tier and `personal-max`
moves to priority 1 until it reaches 60% or resets. You can preview any
future moment with `plan --now`.

## Quick start

Requirements: Go 1.22+ on your workstation (or a
[release binary](https://github.com/reed-yang/sub2api-quota-scheduler/releases)),
sub2api v0.2.0 or compatible on the host, nothing else.

1. **Get the binary.** Download `sub2api-quota-scheduler-linux-amd64` (or
   `-arm64`) from the releases page, or build it:

   ```sh
   sh build.sh          # dist/sub2api-quota-scheduler, static linux/amd64
   ```

2. **Create an admin API key** in the sub2api admin UI (Settings, Admin API
   key, Regenerate). Optionally set the platform scheduling threshold there as
   a backstop for accounts without an explicit reserve.

3. **Write the config.** Copy `deploy/config.example.json` to `config.json`,
   set `group_id`, list the account IDs in your preferred base order, and add
   per-account ceilings where you want a reserve. Leave `mode` as `shadow`.

4. **Install on the host.** Put the binary (the release asset name works as
   is), `config.json`, both unit files and `sub2api-quota-scheduler.logrotate`
   from `deploy/`, and `deploy/install.sh` in one directory, then:

   ```sh
   sudo sh install.sh
   sudo sh -c 'umask 077; echo "SUB2API_QUOTA_SCHEDULER_ADMIN_KEY=admin-..." > /etc/sub2api-quota-scheduler/env'
   sudo systemctl start sub2api-quota-scheduler.service
   journalctl -u sub2api-quota-scheduler -n 3 -o cat
   ```

   The installer copies the binary to `/opt/sub2api-quota-scheduler`, the config to
   `/etc/sub2api-quota-scheduler/config.json`, and enables the timer. The service
   runs as a dynamic unprivileged user, may only reach `127.0.0.1`, and keeps
   its state in `/var/lib/sub2api-quota-scheduler`.

   When the host has `/etc/logrotate.d`, the installer also installs
   `/etc/logrotate.d/sub2api-quota-scheduler`. Where logrotate runs
   periodically and reads that directory (on Debian, the `logrotate` package's
   daily `logrotate.timer`), it rotates `decisions.jsonl` weekly and keeps the
   12 newest rotated files (about three months while the scheduler runs), all
   but the newest compressed: with Debian's default `logrotate.conf`,
   `decisions.jsonl.1`, `decisions.jsonl.2.gz`, and so on. Other packages can
   create `/etc/logrotate.d` without installing logrotate, so the directory
   alone does not mean the file is read. logrotate only records the file the
   first time it finds it, which is after a run has written it, and the first
   rotation comes within about a week after that. To change the retention,
   edit that file: the installer never replaces an existing copy, so upgrades
   keep the edit.

5. **Watch shadow decisions** for a while:

   ```sh
   sudo tail -n 1 /var/lib/sub2api-quota-scheduler/decisions.jsonl | python3 -m json.tool
   ```

6. **Enable writes** by changing `"mode": "shadow"` to `"mode": "apply"` in
   `/etc/sub2api-quota-scheduler/config.json`. The next run applies the actions; a
   run with nothing to change performs no writes.

Rollback at any time: `sudo systemctl disable --now sub2api-quota-scheduler.timer`.
Priorities, the schedulable flag, and group routing remain ordinary fields
you can edit in the sub2api admin UI.

## Configuration

See [`deploy/config.example.json`](deploy/config.example.json).

| Key | Default | Meaning |
| --- | --- | --- |
| `base_url` | `http://127.0.0.1:8080` | sub2api address; keep it on loopback |
| `admin_key_env` | `SUB2API_QUOTA_SCHEDULER_ADMIN_KEY` | environment variable that holds the admin API key |
| `mode` | `shadow` | `shadow` logs only; `apply` writes |
| `group_id` | required | the sub2api group whose accounts are managed |
| `lookahead_hours` | `72` | how early an expiring window becomes urgent |
| `min_urgent_headroom_percent` | `5` | minimum unused percent worth promoting for |
| `hysteresis_ratio` | `0.2` | relative pressure gap needed to reorder two urgent accounts |
| `rate_limit_grace_minutes` | `0` | ignore a sub2api rate limit that ends within this many minutes (sub2api skips the account itself) |
| `default_ceiling_percent` | `95` | default 7d reserve for `enforce_ceiling` accounts; unreserved accounts use 100% |
| `default_fable_ceiling_percent` | `95` | default `7d_oi` reserve for `enforce_ceiling` accounts; unreserved accounts use 100% |
| `fable_model_pattern` | `claude-fable-*` | routing pattern installed for the Fable reserve |
| `drain_hours` | `0` (off) | drain mode: route everything to a subscription that resets within this many hours |
| `drain_model_pattern` | `claude-*` | routing pattern installed while draining |
| `restart_idle_windows` | `false` | probe idle subscriptions so Anthropic starts their next 7-day window |
| `probe_model` | `claude-haiku-4-5-20251001` | model used for the one-message probe |
| `probe_cooldown_hours` | `6` | minimum gap between probe attempts on one account |
| `accounts[]` | required | ordered list; each has `id`, `name`, `kind` (`relay` or `subscription`), optional `ceiling_percent`, `fable_ceiling_percent`, `enforce_ceiling`, `drain_exempt`, `probe_exempt`, `window_max_age_hours`, `refresh_key_env` (subscriptions only: environment variable holding an API key whose group binds only this account, used to refresh its 7d sample; see step 7) |
| `export` | none | optional usage export for T3 Code; see [Usage export for T3 Code](#usage-export-for-t3-code) |

`relay` accounts (API-key relays with no visible quota) always stay in the
base order. Only the listed accounts are ever read for policy or written. A
relay fed by [`relay-sync`](#relay-sync) is the exception: it carries a real
window, so it is declared `subscription` with `window_max_age_hours` set.

## Commands

```sh
sub2api-quota-scheduler run  --config /etc/sub2api-quota-scheduler/config.json
sub2api-quota-scheduler plan --config /etc/sub2api-quota-scheduler/config.json --state-dir /tmp/qs --now 2026-09-05T05:30:00Z
sub2api-quota-scheduler version
```

`plan` never writes, whatever the config says, and accepts `--now` to preview
a future point in time against live data. `--state-dir` defaults to systemd's
`$STATE_DIRECTORY`.

### relay-sync

A relay account is an API key pointing at another gateway, so sub2api never
sees the subscription window behind it and the scheduler can only rank the
relay by base order. When that upstream is itself a sub2api instance you can
administer, `relay-sync` closes the gap:

```sh
sub2api-quota-scheduler relay-sync --config /etc/sub2api-quota-scheduler/relay-sync.json
```

It logs into the upstream admin API, picks the account with the most 7d
headroom among those that can serve the key, and merges that window into the
local relay account's `extra`. The scheduler then ranks the relay on the same
pressure terms as a direct subscription. See
[`deploy/relay-sync.example.json`](deploy/relay-sync.example.json).

| Key | Default | Meaning |
| --- | --- | --- |
| `upstream_base_url` | required | the other sub2api instance; must be https unless it is loopback |
| `upstream_email_env` / `upstream_password_env` | required | environment variables holding the upstream login, kept in a root-only `EnvironmentFile` |
| `upstream_platform` | `anthropic` | only upstream accounts of this platform are considered |
| `upstream_group_id` | `0` (any) | only upstream accounts in this group are considered |
| `max_sample_age_hours` | `6` | an upstream sample older than this is not copied |

| `local_base_url` | `http://127.0.0.1:8080` | the instance holding the relay account |
| `local_admin_key_env` | `SUB2API_QUOTA_SCHEDULER_ADMIN_KEY` | environment variable holding the local admin key |
| `target_account_id` | required | the local relay account the window is written to |
| `scheduler_config_path` | `/etc/sub2api-quota-scheduler/config.json` | checked before each run; `""` disables |

The sync is one-way and additive: it never writes to the upstream, and on any
failure it writes nothing, so a stalled sync leaves the sample to age out and
the scheduler falls back to the base order. That fallback is what
`window_max_age_hours` is for, and it is why `relay-sync` refuses to run unless
the target account is configured to use it — a window written onto an account
the scheduler still calls a `relay`, or one with no age bound, is either
ignored or trusted forever. An idle upstream with nothing fresh to copy is
reported and exits 0, so the timer does not fail every quarter hour.

Set the account's `window_max_age_hours` above `max_sample_age_hours`, or the
scheduler will discard windows the sync just wrote: the timestamp that travels
with the window is the upstream's own sample time, which can already be hours
old when it is copied. With the defaults, `8` leaves the window ranked while
the sync is healthy and discards it within about two hours of the sync or the
upstream going quiet.

The upstream password is a real credential for someone else's gateway. Keep it
in `/etc/sub2api-quota-scheduler/relay-sync.env` at mode 0600, and note that
the run needs it only to mint a token, which is cached at mode 0600 under the
state directory and reused until it expires.

## Usage export for T3 Code

[T3 Code](https://github.com/pingdotgg/t3code) can show quota bars from an
HTTP usage source: a URL that returns each account's quota windows as JSON.
With an `export` block, every `run` that succeeds (shadow or apply; `plan`
never does) also writes that document for the accounts you list, Claude and
OpenAI alike, so T3 Code, or a script, can read each subscription's weekly
window.

```json
"export": {
  "path": "usage.json",
  "accounts": [
    { "id": 8, "label": "team-plan", "provider_instance_id": "claudeAgent" },
    { "id": 3, "label": "gpt-pro", "provider_instance_id": "codex" }
  ]
}
```

- `path` is relative to the state directory unless absolute. The systemd unit
  may only write its state directory, so keep it relative and publish the file
  from there, for example with a root `ExecStartPost=` that copies it to a
  temporary name in a directory your web server serves and renames that over
  the served file, so a reader never gets a partial copy. Keep the file's
  modification time in the copy (for example `cp --preserve=timestamps`): a
  run whose export fails still succeeds, so `ExecStartPost=` still runs, and a
  plain copy would make the previous data look new. Skip the copy while the
  file does not exist yet: a failing `ExecStartPost=` marks the unit failed
  although the run succeeded. A path that names the scheduler's own
  `state.json`, `state.json.tmp` or `decisions.jsonl`, in any spelling of the
  state directory, is refused as an export error.
- `accounts[]` lists a sub2api account `id`, the `label` to show, and
  optionally the T3 Code `provider_instance_id` the quota belongs to. These
  accounts are independent of the policy `accounts[]` and of `group_id`: the
  export lists every sub2api account, across groups, and picks these.
- Each account is written as `sub2api-<id>` with one window
  `{"id": "7d", "kind": "weekly", "label": "7-day", "usedPercent", "resetsAt"}`.
  Anthropic accounts use `passive_usage_7d_utilization` × 100 and
  `passive_usage_7d_reset`; OpenAI accounts use `codex_7d_used_percent` and
  `codex_7d_reset_at`. `usedPercent` is clamped to 0–100 but not rounded,
  and `resetsAt` is UTC RFC 3339 with fractional seconds when the reset has
  them, so a reader's thresholds compare against the values sub2api stored.
- An account that is not active and schedulable, lacks either value, has a
  reset that has passed by the time the accounts are listed, or is missing
  from sub2api gets `"windows": []`, so a reader sees no data rather than 0%
  used.
- sub2api account names never appear in the file (one can be an email
  address); only your labels do. The file holds no secrets but does show
  your usage, so serve it only on a private network.
- The file is replaced atomically (temporary file in the same directory, mode
  0644, rename) after a run that succeeds. A run that fails, for example on a
  policy account missing from sub2api, leaves the previous file in place, so
  its age shows that the data stopped updating. If listing the accounts or
  writing the file fails, the run prints `export: <error>` to stderr and keeps
  the previous file; its decision, writes and exit status are the same as
  without the export. A page that lacks its items or page count, or
  contradicts the page count, fails the listing rather than ending it, so such
  a listing never replaces the file. The pages are separate requests, not one
  snapshot: an account that moves between pages while they are read can be
  missed, and that run's file then shows it with `"windows": []`. A failed
  listing is reported by page, HTTP status and sub2api code, or an error
  category such as a timeout, never with sub2api's message, which can name
  accounts.

The result looks like this:

```json
{
  "version": 1,
  "accounts": [
    {
      "id": "sub2api-8",
      "label": "team-plan",
      "providerInstanceId": "claudeAgent",
      "windows": [
        { "id": "7d", "kind": "weekly", "label": "7-day", "usedPercent": 9, "resetsAt": "2026-12-05T05:00:00Z" }
      ]
    },
    { "id": "sub2api-3", "label": "gpt-pro", "providerInstanceId": "codex", "windows": [] }
  ]
}
```

## Safety properties

- Reads: `GET /api/v1/admin/accounts?group=<id>` and `GET /api/v1/admin/groups/<id>`.
- With `export`: `GET /api/v1/admin/accounts?page=<n>&page_size=100` without a
  group filter, following every page. Only the id, platform, status,
  schedulable flag and the 7d fields of `extra` are used; credentials in the
  response are never decoded.
- `relay-sync` additionally reads `GET /api/v1/admin/accounts/<id>` locally and,
  on the upstream, `POST /api/v1/auth/login` and `GET /api/v1/admin/accounts`.
  Its only write is `POST /api/v1/admin/accounts/bulk-update` carrying one
  account id and three `passive_usage_*` keys, which merges rather than
  replaces `extra`; the write is read back and the run fails if it did not
  land. It never writes to the upstream. HTTP redirects are not followed, so a
  redirect can never replay the login body to another host, and failures report
  the status code only, never a response body that could echo the credential.
- Writes, apply mode only: `PUT /api/v1/admin/accounts/<id>` with
  `{"priority": n}`, `POST /api/v1/admin/accounts/<id>/schedulable`, and
  `PUT /api/v1/admin/groups/<id>` with `model_routing` and
  `model_routing_enabled`. No request ever carries `extra`, `credentials`,
  `group_ids`, or `status`; a full `extra` update in sub2api replaces the map
  and would wipe the passive usage data.
- With `restart_idle_windows`: `POST /api/v1/admin/accounts/<id>/test` with
  `{"model_id": ...}`, at most once per cooldown per account and three per
  run, only for a window sub2api's last sample shows as ended (or an account
  with no sample). This sends one real message through the account (a few
  hundred tokens). Side effects inside sub2api: a successful test clears the
  account's rate-limit bookkeeping; an upstream 403 makes sub2api set the
  account's status to `error`, which removes it from scheduling everywhere,
  and the scheduler will neither probe nor re-enable it afterwards.
- With `refresh_key_env`, apply mode only: `POST /v1/messages` carrying
  `model`, `max_tokens: 1`, and one "hi" message, sent with that account's
  own API key, at most once an hour per account and three per run, only while
  sub2api's last sample shows the window ended (or none). This is one real
  message through the account's dedicated group.
- A failure to read the group or its accounts at the start of a run, or a
  missing account, aborts the run before any write. The export's listing
  comes after the run's writes, and its failure does not undo them.
- All writes go through the audited admin API; nothing touches PostgreSQL or
  Redis directly.
- The admin key and refresh keys are read from the environment and never
  logged. See [SECURITY.md](SECURITY.md).

## Compatibility

| sub2api | Status |
| --- | --- |
| v0.2.0 | Tested; in daily use by the author |
| Older 0.1.x | Untested; the admin endpoints above existed for a while but check `extra` field names |
| Newer | Please report; if upstream ships native reset-aware scheduling this project can retire |

Platform: any Linux with systemd (`amd64` and `arm64` binaries are released).
The scheduler itself is a plain executable and can be run by cron or by hand.

## Limitations

- One priority per account: ordering uses the account-wide 7-day window. The
  Fable `7d_oi` window is used only for the reserve, not for ordering.
- Granularity is the timer interval. Five minutes is plenty for session-level
  allocation; this is not a per-request scheduler.
- Passive usage data is refreshed only when an account serves a request.
  Stale usage is a safe lower bound; the reset timestamp is what matters.
  sub2api's "active" usage query only reaches Anthropic for `oauth`
  accounts; for `setup-token` accounts it returns a local estimate, so the
  scheduler does not use it.
- After a probe the window is an estimate (probe time plus seven days,
  rounded up to the hour) until the first real response through that
  account. If Anthropic anchors the window differently for your plan, the
  sampled reset wins.
- In the decision log, `hours_to_reset` is `null` and `headroom_percent` is
  the full ceiling for windows without a deadline.
- It can only steer traffic that exists. If nobody sends requests, expiring
  capacity still expires.

## Roadmap

- [x] Drain mode: move existing sessions onto an expiring account (0.2.0).
- [x] Restart idle windows with a one-message probe (0.3.0).
- [ ] Per-model ordering using the `7d_oi` window for Fable-class models.
- [ ] Weighted allocation across several urgent accounts, if sub2api exposes
      a lever for it (see [#979](https://github.com/Wei-Shaw/sub2api/issues/979)).
- [ ] Other platforms for which sub2api records 5h/7d windows.
- [ ] Optional Prometheus-style metrics endpoint for the decision log.

Have a use case? Open an issue with the situation and the decision log line.

## FAQ

**Will it move my running Claude Code session to another account?**
Not by reordering: sub2api's sticky binding keeps existing sessions in place.
Two optional features can move sessions, and both are off unless you enable
them: the hard reserve on an account you marked `enforce_ceiling`, and drain
mode, which deliberately pulls every session onto an account whose weekly
window is about to reset.

**Why does an urgent account still not get all the traffic?**
Three things the scheduler cannot change: sub2api rewrites a session's sticky
binding when a request fails over (one transient upstream error is enough),
an account that hits its 5-hour limit is excluded until that window ends, and
a 7-day window simply cannot be drained in a few hours. Drain mode addresses
the first two by routing rather than ordering.

**Why does an account that just reset get no traffic for days?**
Because its next 7-day window has not started: Anthropic opens it at the
first message, and an account sitting behind the relay in the base order
never sends one. Enable `restart_idle_windows` and the scheduler sends that
first message itself, so the account becomes urgent again a week later.

**Why not patch sub2api?**
Because you would have to re-patch on every release. The sidecar uses public
admin endpoints and stable `extra` field names, and is a one-line disable if
anything drifts.

**Does it need database or Redis access?**
No. Loopback HTTP to the admin API is the only dependency.

**Can I run it from cron instead of systemd?**
Yes: run `sub2api-quota-scheduler run --config ... --state-dir <dir>` with the
key in the environment. The systemd unit just adds sandboxing. The installed
logrotate file covers only `/var/lib/sub2api-quota-scheduler/decisions.jsonl`,
so a decision log in another state directory needs its own rotation.

## Contributing

Bug reports with a decision log line, compatibility notes for other sub2api
versions, and small focused pull requests are all welcome. See
[CONTRIBUTING.md](CONTRIBUTING.md). Development loop:

```sh
gofmt -l . && go vet ./... && go test ./...
```

## Related

- [Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api), the gateway this
  project schedules for.
- [sub2api#5583](https://github.com/Wei-Shaw/sub2api/issues/5583), the
  upstream request for unified 5h/7d reset-aware scheduling.

## License

[MIT](LICENSE). This project does not include or link any sub2api code; it
talks to sub2api over its HTTP admin API.

## Multi-group deployment (0.6)

Keep the existing root policy and add an `additional_groups` array of policy
objects. Each needs its own `group_id`, `accounts` and `mode`. Only `apply`
writes priorities, routing or availability. `plan` and `shadow` log proposals.
The root retains its state and each additional policy uses `group-<id>/`.
Account priorities are global, so each account can have only one policy owner.
Filter the shared decisions log by `group_id` and `mode`.

Set `reset_signals` on an OpenAI policy and specify each account's `plan`
(including `sci` and `relay`). Credit reads use GET at most hourly. Set
`watch_credit` to flag a live credit as soon as usage reaches 50 percent.
No credit is consumed. Forecast data comes from codex-reset.com. Missing
or stale data confers no ranking bonus. The export keeps T3 version 1 and
adds `schemaVersion` 2, `groups`, `signals` and `alerts`. The quota window
records the real duration, including 30-day Codex windows.

For the loopback-only systemd scheduler, install
`deploy/sub2api-quota-signals.service` in /etc/systemd/system and
`deploy/signals.conf` in the scheduler unit's drop-in directory. This
oneshot fetches the public forecast with no credential environment and
passes it to the scheduler in a cache file. It needs no separate timer.

For relay-sync, replace the single target with `links`, each containing
`source_id`, `target_id` and `platform` (anthropic or openai). Keep
`probe_exempt` and a finite `window_max_age_hours` on relay targets.
Only the local API key account receives additive metadata.

Optional Linux integration assumes a local PostgreSQL database named
`sub2api` and the standard installation paths. Install `deploy/pool.py`
beside the binary and `deploy/pool.conf` as a scheduler unit drop-in.
The adapter uses local postgres peer access for aggregates and conditional
updates of `api_keys.rate_limit_1d`. Configure `external_keys` (numeric IDs),
`external_daily_cap` (USD) and `floor_percent` per group. Below the floor
only apply policies can tighten a limit. The previous limit is journaled
under /var/lib/quota-pool and restored on recovery unless manually changed.
Run `python3 /opt/sub2api-quota-scheduler/pool.py rollback` before uninstall.
