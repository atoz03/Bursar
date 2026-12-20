# Troubleshooting

**English** | [简体中文](zh-CN/troubleshooting.md)

Symptoms grouped by where they appear. Start with `/readyz` — most controller-side problems are database problems.

## Controller will not start

**`配置校验失败` / config validation failed.** `Validate()` rejected the configuration. The message names the field. Common causes: `agent_token`, `admin_token`, or `auth_secret` empty; `auth_secret` shorter than 16 characters while `session_hours > 0`; `limited_threshold` not below `warning_threshold`; `internal_listen_addr` set without a certificate and key; `metrics_max_report_age_hours` not at least one day shorter than `telemetry_retention_days`; `telemetry_prune_time` inside 02:00–03:59.

**`未找到默认配置文件` / no default config file.** The controller looks for `CONTROLLER_CONFIG`, then `../config/controller.yaml`, then `config/controller.yaml`. Pass `--config` explicitly.

**`连接数据库失败` / database connection failed.** Check the DSN, that PostgreSQL is running, and that credentials match. In Docker, the DSN host is the service name `postgres`, not `127.0.0.1`.

**`数据库迁移失败` / migration failed.** A migration errored, and the controller refuses to start on a partially migrated schema. Read the error, restore from backup if needed, and do not delete migration rows to force startup.

**Environment overrides are ignored.** Only `GPUOPS_*` variables are read, and only when non-empty. An empty value means "unset" and leaves the YAML value in place. `GPUOPS_DRY_RUN` and `GPUOPS_COOKIE_SECURE` must be a boolean word (`true`/`false`/`1`/`0`/`yes`/`no`/`on`/`off`); anything else fails startup.

## Readiness and health

| Response | Meaning |
| --- | --- |
| `/healthz` OK, `/readyz` 503 | The process is up; PostgreSQL is unreachable |
| Both fail | The controller is not listening, or you have the wrong port |
| `/readyz` OK but the UI is blank | `web/dist` was not found or not built |

The default port is now `8080`. Deployments created before this change used `60039` — check `listen_addr` if a previously working URL stops responding.

## Web UI

**Blank page or 404 on every route.** The controller only serves the UI when it finds a build. Run `pnpm --dir web build`, or set `web_dir` explicitly. Auto-detection tries `../web/dist` then `web/dist` relative to the working directory, so starting the controller from an unexpected directory silently disables the UI.

**API calls fail in `pnpm dev`.** Vite proxies `/api`, `/metrics`, and `/healthz` to `127.0.0.1:8080`. The controller must be listening there.

**Logged out immediately after logging in.** With `cookie_secure: true` over plain HTTP the browser discards the cookie. Either serve HTTPS or set `cookie_secure: false` for local work.

**`csrf_required` on every write.** The client must send `X-CSRF-Token` from `GET /api/auth/me`. This also appears when a session cookie is being replayed by a tool that does not carry the header.

**The capacity trend is empty.** It needs at least one completed day of process samples, and the first aggregation runs about two minutes after the controller starts. On an HA standby it shows what was copied from the primary.

**Everyone was logged out at once.** `auth_secret` changed. Sessions are signed with it, so changing it invalidates all of them.

## Authentication and access

**`401 unauthorized` on `/api/admin/*` with a token.** The header must be exactly `Authorization: Bearer <admin_token>`, and the token must match `admin_token` byte for byte, including length.

**`403 forbidden` for a power user.** The account authenticated but lacks the permission bit for that route. Grant it under Admin → Power users.

**`401` on `/api/users/<name>/balance`.** This endpoint now requires a credential. Use `admin_token`, an agent token, an administrator session, or the user's own session. Node-side helpers read a token from `GPUOPS_QUERY_TOKEN` or `/etc/gpu-ops/query-token`.

**`404 用户不存在` on a balance query.** The user has no row yet. The endpoint no longer creates one as a side effect; the row appears once the user is provisioned or first reported by an agent.

**`401` when scraping `/metrics`.** Scrapers must send `Authorization: Bearer <admin_token>` or `X-Agent-Token`.

## Agents

**A node never appears.** Check reachability to `CONTROLLER_URL` from the node, then the agent journal for `401`. With `agent_node_token_enforce: true`, the token must be the one registered for that exact `NODE_ID`.

**A node disappears after a rename.** `node_id` is the identity key. Renaming creates a new node and orphans the old history.

**Reports arrive but nothing is charged.** Check `dry_run`. In dry-run mode usage is recorded and cost is calculated, but balances are not deducted.

**Charges look too high or too low.** The controller converts samples using `interval_seconds` from the report, falling back to `sample_interval_seconds`. A mismatch between the agent's real interval and the configured value scales every charge. Also confirm the GPU model in `resource_prices` matches what the node reports, or the fallback `default_price_per_minute` is being used.

**Duplicate charges.** Deduplication is keyed on `report_id`. Duplicates almost always mean two agent instances are running on one node.

**Which agent gets `401`?** The response is always `unauthorized`, but the controller log names the cause once per source every ten minutes: `[auth] 节点接口 401：reason=missing_token|invalid_token|node_not_authorized node=… ip=… route=…`. `invalid_token` means the token matches no configured token; `node_not_authorized` means a valid token was used for a node it does not belong to, typically a per-node token copied to the wrong host while `agent_node_token_enforce` is on.

**`422` on `/api/metrics`.** The report is older than `metrics_max_report_age_hours`, or a replay carries no valid timestamp. The agent moves such reports to `pending.dead.jsonl` instead of retrying them. Check the node clock first; see [Node agent](node-agent.md#report-backlog-and-dead-letters) to requeue dead letters.

**SSH key sync fails.** The user's page shows the node's reason. `The node agent is too old to sync SSH keys` (`节点 Agent 版本过旧，尚不支持公钥同步`) means the agent predates key sync and needs an upgrade. The other reasons name what the agent found in the home directory, such as a symbolic link or damaged markers; see [Node agent](node-agent.md#managed-ssh-keys). Fix it on the node and sync again.

## Database

**`too many connections`.** Other clients are consuming the pool, or several controllers point at one database. Only one controller should write to a database.

**Queries slow down over time.** `usage_records` grows until process-sample retention is set under Admin → Process audit. `node_runtime_snapshots` and `metric_reports` are pruned daily according to `telemetry_retention_days`; an existing large `metric_reports` table benefits from building `idx_metric_reports_timestamp` with `CREATE INDEX CONCURRENTLY` before upgrading, so migration `0089` has nothing left to build. The same applies to a large `usage_records` table and `idx_usage_username_timestamp` (migration `0100`); see [Operations](operations.md#upgrades).

**Deleting a usage range did not free disk space.** PostgreSQL reuses the space internally. Run `VACUUM` if you need it returned to the filesystem.

## Docker

**`set POSTGRES_PASSWORD in .env`.** Compose refuses to start without the secrets. `cp .env.example .env` and fill in every value.

**The controller container restarts repeatedly.** `docker compose --profile full logs controller`. Usually a rejected configuration value or an unreachable database.

**Health check never passes.** The check runs `/app/controller --healthcheck`, which probes `/readyz` on the port from `GPUOPS_LISTEN_ADDR`. If you override that variable, the check follows it. `start_period` is 30s to allow for migrations; a very large migration backlog on first start can exceed it.

**Port already in use.** Change `CONTROLLER_PUBLISH` in `.env`. It only changes the host-side port; the container still listens on 8080.

## SSH guard

**Nobody can log in to a node.** The guard denies unregistered accounts, and `SSH_GUARD_FAIL_OPEN=0` denies everyone when the controller is unreachable. Use console access, set `SSH_GUARD_FAIL_OPEN=1`, or add the account to `SSH_GUARD_EXCLUDE_USERS`.

**A registered user is still blocked.** The node uses cached lists synced every `SSH_GUARD_SYNC_INTERVAL`. Check that the registry endpoints return the expected users for that node.

## Collecting diagnostics

```bash
curl -fsS http://127.0.0.1:8080/readyz
sudo journalctl -u gpu-controller -n 200 --no-pager
sudo journalctl -u gpu-node-agent -n 200 --no-pager
docker compose --profile full logs --tail 200 controller
bash scripts/check_status.sh
```

Redact tokens, DSNs, hostnames, and usernames before sharing any of this in a public issue.
