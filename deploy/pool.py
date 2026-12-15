#!/usr/bin/env python3
"""Local PostgreSQL adapter. Run before and after the scheduler in the systemd unit."""
import datetime as dt
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

CONFIG = Path("/etc/sub2api-quota-scheduler/config.json")
STATE = Path("/var/lib/sub2api-quota-scheduler")
LEDGER = Path("/var/lib/quota-pool/limits.json")
UTC = dt.timezone.utc


def sql(query):
    result = subprocess.run(
        ["/usr/sbin/runuser", "-u", "postgres", "--", "/usr/bin/psql", "-XAtq",
         "-v", "ON_ERROR_STOP=1", "sub2api"], input="SET statement_timeout='20s';\n"+query,
        text=True, capture_output=True, check=True, timeout=25)
    return json.loads(result.stdout)


def save(path, value, public=False):
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False, mode="w") as out:
        json.dump(value, out)
        if public:
            os.fchmod(out.fileno(), 0o644)
    os.replace(out.name, path)


def collect():
    # Count a rolling 15-minute spike even when its peak falls between timer ticks.
    data = sql("""
    BEGIN READ ONLY;
    WITH spikes AS (
      SELECT group_id, count(*) OVER
        (PARTITION BY group_id ORDER BY created_at RANGE BETWEEN INTERVAL '15 minutes' PRECEDING AND CURRENT ROW) AS n
      FROM ops_error_logs WHERE status_code=503 AND error_message ILIKE '%no available%'
        AND created_at >= now()-interval '21 minutes' AND group_id IS NOT NULL
    ), daily AS (
      SELECT group_id,api_key_id,sum(total_cost)/7 AS rate FROM usage_logs
      WHERE created_at>=now()-interval '7 days' AND group_id IS NOT NULL AND api_key_id IS NOT NULL
      GROUP BY 1,2
    ), controls AS (
      SELECT DISTINCT ON (extra->'params'->>'id') extra->'params'->>'id' AS id,
        user_agent='sub2api-quota-scheduler' AND auth_method='admin_api_key' AS owned
      FROM audit_logs WHERE action='admin.accounts.schedulable.create' AND status_code BETWEEN 200 AND 299
        AND extra->'params'->>'id' IS NOT NULL ORDER BY extra->'params'->>'id',created_at DESC
    )
    SELECT json_build_object('at',now(),
      'spikes',(SELECT json_object_agg(group_id,n) FROM (SELECT group_id,max(n) AS n FROM spikes GROUP BY 1) s),
      'owned',(SELECT json_object_agg(id,owned) FROM controls),
      'daily',(SELECT json_object_agg(group_id,rates) FROM
          (SELECT group_id,json_object_agg(api_key_id,rate) AS rates FROM daily GROUP BY 1) d));
    COMMIT;
    """)
    save(STATE / "metrics.json", data, public=True)


def change(key, group, before, after):
    # No customer-supplied text or bearer material enters the query or journal.
    assert all(type(x) is int and x > 0 for x in (key, group))
    assert all(type(x) in (int, float) and 0 <= x < 1e9 for x in (before, after))
    return sql(f"""
        WITH changed AS (
            UPDATE api_keys SET rate_limit_1d={after},updated_at=now()
             WHERE id={key} AND group_id={group} AND deleted_at IS NULL
               AND rate_limit_1d={before} RETURNING id
        ) SELECT count(*) FROM changed;
    """)


def reconcile(rollback=False):
    ledger = json.loads(LEDGER.read_text()) if LEDGER.exists() else {}
    desired = {}
    if not rollback:
        cfg = json.loads(CONFIG.read_text())
        export = json.loads((STATE / "usage.json").read_text())
        at = dt.datetime.fromisoformat(export["metrics_at"].replace("Z", "+00:00"))
        if not 0 <= (dt.datetime.now(UTC) - at).total_seconds() <= 300:
            raise ValueError("stale pool observation")
        summaries = {s["id"]: s for s in export["groups"]}
        for group in [cfg, *cfg.get("additional_groups", [])]:
            gid, cap = group["group_id"], group.get("external_daily_cap", 0)
            if not cap or group.get("mode") != "apply":
                continue
            summary = summaries.get(gid)
            if not summary or not summary["headroom_known"]:
                continue
            if summary["below_floor"]:
                for key in group["external_keys"]:
                    desired[str(key)] = [gid, cap]
    live = sql("""SELECT coalesce(json_object_agg(id,json_build_array(group_id,rate_limit_1d,status)), '{}')
                  FROM api_keys WHERE deleted_at IS NULL;""")
    for key, (gid, old, cap) in list(ledger.items()):
        if live.get(key, [])[:2] != [gid, cap]:
            # Preserve an operator override until this episode ends.
            if key in desired:
                continue
        elif desired.get(key) == [gid, cap]:
            continue
        else:
            change(int(key), gid, cap, old)
        del ledger[key]
        save(LEDGER, ledger)
    for key, (gid, cap) in desired.items():
        if key in ledger or key not in live:
            continue
        bound, old, status = live[key]
        if bound == gid and status == "active" and (old == 0 or old > cap):
            ledger[key] = [gid, old, cap]
            save(LEDGER, ledger)
            change(int(key), gid, old, cap)


if __name__ == "__main__":
    {"collect": collect, "reconcile": reconcile, "rollback": lambda: reconcile(True)}[sys.argv[1]]()
