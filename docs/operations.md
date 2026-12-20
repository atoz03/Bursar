# Operations

**English** | [简体中文](zh-CN/operations.md)

Day-to-day lifecycle, upgrade, and recovery procedures for a running deployment.

## Service lifecycle

### Controller from source

```bash
sudo systemctl status gpu-controller
sudo systemctl restart gpu-controller
sudo journalctl -u gpu-controller -f
```

### Controller in Docker

```bash
docker compose --profile full ps
docker compose --profile full restart controller
docker compose --profile full logs -f controller
```

### Node agent

```bash
sudo systemctl status gpu-node-agent
sudo journalctl -u gpu-node-agent -f
```

## Health checks

| Endpoint | Meaning |
| --- | --- |
| `GET /healthz` | The process is serving HTTP |
| `GET /readyz` | The process is serving HTTP **and** PostgreSQL responds |
| `GET /metrics` | Aggregate counters; requires an operator credential |

```bash
curl -fsS http://127.0.0.1:8080/readyz
curl -fsS -H "Authorization: Bearer <admin_token>" http://127.0.0.1:8080/metrics
```

Use `/readyz` for load-balancer and container health checks. `/healthz` returns success even when the database is down, so it cannot stand in for readiness.

`scripts/check_status.sh` runs a broader fleet check and honours `CONTROLLER_URL`.

## Monitoring

The controller exposes a small set of Prometheus-format counters:

| Metric | Meaning |
| --- | --- |
| `gpuops_controller_reports_total` | Accepted agent reports |
| `gpuops_controller_reports_duplicate_total` | Reports rejected as duplicates |
| `gpuops_controller_usage_records_total` | Usage rows written |
| `gpuops_controller_actions_notify_total` | Notify actions issued |
| `gpuops_controller_actions_block_user_total` | Block actions issued |
| `gpuops_controller_actions_unblock_user_total` | Unblock actions issued |
| `gpuops_controller_actions_kill_process_total` | Process termination actions issued |
| `gpuops_controller_actions_set_cpu_quota_total` | CPU quota actions issued |
| `gpuops_controller_actions_set_memory_limit_total` | Memory limit actions issued |
| `gpuops_controller_last_report_unix` | Unix timestamp of the most recent report |
| `gpuops_controller_reports_replay_total` | Replayed reports accepted from an agent's backlog |
| `gpuops_controller_reports_replay_duplicate_total` | Replayed reports already recorded, skipped |
| `gpuops_controller_replay_usage_records_total` | Usage rows written from replays |
| `gpuops_controller_reports_rejected_4xx_total` | Reports rejected with a 4xx status |
| `gpuops_controller_reports_failed_5xx_total` | Reports that failed with a 5xx status |
| `gpuops_controller_reports_too_old_total` | Reports rejected with `422` as older than `metrics_max_report_age_hours` (also counted as 4xx) |
| `gpuops_controller_system_account_processes_dropped_total` | Processes of system accounts dropped from reports and never billed |
| `gpuops_controller_agent_auth_missing_token_total` | Agent requests without `X-Agent-Token` |
| `gpuops_controller_agent_auth_invalid_token_total` | Agent requests with an unknown token |
| `gpuops_controller_agent_auth_node_not_authorized_total` | Agent requests whose valid token is not allowed for that `node_id` |

Scraping requires a credential. In a Prometheus job:

```yaml
scrape_configs:
  - job_name: gpu-ops
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/gpuops-admin-token
    static_configs:
      - targets: ["controller.example.org:8080"]
```

Alert on `gpuops_controller_last_report_unix` falling behind: a fleet-wide gap means agents stopped reporting, which silently stops accounting and enforcement.

Agent `401` responses stay `{"error":"unauthorized"}`; the controller log names the reason once per source every ten minutes: `[auth] 节点接口 401：reason=<missing_token|invalid_token|node_not_authorized> node=<id> ip=<addr> route=<path>`. An unknown token is identified by a short fingerprint (`token_sha8=`), a token used for the wrong node by its owner (`token_owner=`); the token itself is never logged.

## Routine checks

**Daily.** Confirm every expected node is reporting (Admin → Nodes shows agent health and last-seen). Review security events.

**Weekly.** Review pending registrations and account-binding requests. Check backup and backup-verify status on the Admin → Status page.

**Monthly.** Confirm the monthly points reset ran as configured. Review prices against the actual hardware inventory. Review administrator accounts and their permission bits.

## Upgrades

Take a database backup first. Migrations are forward-only; rolling back means restoring.

If `usage_records` holds millions of rows, build the index of migration `0100` before the upgrade. Building it at startup blocks writes to the table and counts against the 30 seconds all migrations share:

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_usage_username_timestamp ON usage_records(username, timestamp DESC);
```

### From source

```bash
git fetch --tags
git checkout <tag>
pnpm --dir web install --frozen-lockfile
pnpm --dir web build
go build -o /opt/gpu-controller/controller ./controller
sudo systemctl restart gpu-controller
curl -fsS http://127.0.0.1:8080/readyz
```

### From a release artifact

Build once, then deploy the same files to the controller and every node instead of compiling on each host:

```bash
bash scripts/build_release_artifacts.sh --ref <tag>      # release/<commit>-<build time>/
bash scripts/deploy_controller_artifact.sh --artifact release/<dir> --dry-run
bash scripts/deploy_controller_artifact.sh --artifact release/<dir>
```

`build_release_artifacts.sh` builds from `git archive`, so uncommitted or ignored files never reach the artifact, and writes `gpu-controller`, `node-agent`, `web-dist.tar.gz`, the node-side scripts, a migration manifest, and `SHA256SUMS`. `deploy_controller_artifact.sh` checks the artifact against its manifests and against the migrations in the checkout the service starts from, takes an immediate database backup, keeps the current binary and `web/dist` under `/var/backups/gpu-controller/<STAMP>/`, swaps them atomically, and rolls back by itself if `/healthz` does not recover. It refuses to restart the controller while `ha_sync_worker.sh` is running. `--rollback <STAMP>` restores a backup; migrations are not reverted.

### With Docker

```bash
git fetch --tags && git checkout <tag>
docker compose --profile full build controller
docker compose --profile full up -d controller
docker compose --profile full ps
```

### Node agents

Upgrade agents after the controller. Roll one node first, confirm it reports, then continue. `scripts/deploy_installed_nodes_only.sh` rolls out to nodes that already have the agent installed.

With a release artifact, `scripts/deploy_node_agent_artifact.sh` replaces only the binary:

```bash
bash scripts/deploy_node_agent_artifact.sh --artifact release/<dir> --nodes node-01 --dry-run
bash scripts/deploy_node_agent_artifact.sh --artifact release/<dir> --nodes node-01
bash scripts/deploy_node_agent_artifact.sh --artifact release/<dir> --all --exclude node-01 --parallel 4
bash scripts/deploy_node_agent_artifact.sh --rollback latest --nodes node-01
```

On each node it runs `install_agent_local.sh AGENT_BINARY_ONLY=1`, which verifies the checksum, backs up the old binary under `/var/backups/gpu-node-agent`, swaps it atomically, restarts only `gpu-node-agent`, and rolls back if the new binary does not stay up. It does not touch tokens, the environment file, the unit, sshd, PAM, or the firewall, and it confirms that GPU jobs running before the swap are still running. Results go to `~/gpuops-agent-deploy-reports/<timestamp>/`. The same script can check and configure node time sync with `--time-sync check|prepare|apply|rollback --time-server <address>`; see [Node agent](node-agent.md#time-sync).

### Version skew

The controller accepts reports from older agents. Do not run a newer agent against an older controller: agents may send fields the controller does not understand.

A feature that needs a newer agent reports that per node: SSH key sync fails on a node, with the reason on the user's page, until its agent is upgraded.

## Database maintenance

Migrations run automatically at controller startup, in order, from `database/migrations/`. Startup fails if a migration fails; the controller does not start with a partially migrated schema.

Usage records grow continuously. Set process-sample retention in the data tools on Admin → Process audit, or call the retention API. A setting of N days keeps exactly the trailing N×24 hours and advances continuously; the drawer shows how many samples exist, how far back they reach, and how many a new window would delete before you save it. Daily usage summaries are never pruned, so totals outlive the raw rows. `POST /api/admin/usage/delete-range` deletes a date range irreversibly — take a backup first and check the range estimate endpoint before running it; the affected daily summaries are reduced by exactly the deleted rows.

The capacity trend reads `node_gpu_daily_usage`, one small row per node and day, which the controller aggregates from the raw samples and never prunes. Days whose raw samples were pruned before they were aggregated cannot be filled in later.

Telemetry tables (`node_runtime_snapshots`, `metric_reports`) are pruned once a day at `telemetry_prune_time` in small batches; see [Configuration](configuration.md#telemetry-retention).

## Rotating secrets

**Agent token.** Put the current token in `agent_legacy_tokens`, set the new value as `agent_token`, restart the controller, roll the new token to every node, then clear `agent_legacy_tokens` and restart again.

**Admin token.** Change `admin_token` and restart. Every script holding the old value must be updated; there is no rotation window.

**Auth secret.** Changing `auth_secret` invalidates all browser sessions immediately. Everyone must sign in again. This is also the fastest way to force a global logout.

**Database password.** Update PostgreSQL, then the DSN (or `GPUOPS_DATABASE_DSN`), then restart.

## Incident playbook

**Agents stopped reporting.** Check `/readyz`. If the database is down, fix it first — the controller cannot accept reports without it. Enforcement pauses while reports are missing. Agents queue the reports the controller did not accept and replay them once it answers again, as long as they are younger than `metrics_max_report_age_hours`; usage from a period when the agent itself was not running is not recorded and cannot be reconstructed.

**Wrong charges.** Set `dry_run: true` and restart to stop deductions while you investigate. Compare `usage_records` against node reality before adjusting balances.

**Suspected credential compromise.** Rotate the affected token as above. For `auth_secret`, rotating also logs everyone out. Review security events and administrator audit notes.

**Accidental mass enforcement.** Unblock affected users from Admin → Users, then set `dry_run: true` until the policy is corrected.

## Related

- [Backup and HA](backup-and-ha.md)
- [Troubleshooting](troubleshooting.md)
- [Security model](security.md)
