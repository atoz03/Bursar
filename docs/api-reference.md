# API Reference

**English** | [简体中文](zh-CN/api-reference.md)

The HTTP contract for agents, node-side helpers, and operator scripts. This is a catalogue of the important endpoints, not an exhaustive list of every route.

## Authentication

| Caller | Mechanism |
| --- | --- |
| Node agent | `X-Agent-Token: <token>` |
| Operator script | `Authorization: Bearer <admin_token>` |
| Browser | HttpOnly session cookie issued by `POST /api/auth/login` |
| HA peer | `X-HA-Token: <token>` |

**CSRF.** When authenticating with a session cookie, every non-GET request must carry `X-CSRF-Token`, taken from the `csrf_token` field of `GET /api/auth/me`. Requests without it return `403 csrf_required`.

**Listener placement.** When `internal_listen_addr` is configured, agent, registry, and HA routes are served only on the internal listener (default `8081`). When it is empty, they are also mounted on the Web listener (default `8080`).

**Compression and freshness.** The Web listener gzip-compresses text and JSON responses of 1 KB or more when the request accepts it. Cluster-wide data that pages poll — the node list and metrics, cluster health, storage, idle GPUs, and live nodes — is read from a snapshot up to 3 seconds old (5 seconds for per-account storage usage). Every write under `/api/admin` clears it. Permissions are checked on each request, so revoked access takes effect immediately.

## Health and metrics

### `GET /healthz`

No authentication. Returns `{"ok":true}` while the process is serving HTTP. It does not check the database.

### `GET /readyz`

No authentication. Returns `{"ok":true,"database":true}`, or `503` with `{"ok":false,"database":false}` when PostgreSQL is unreachable. Use this for load balancer and container health checks.

### `GET /metrics`

Requires `admin_token`, an agent token, or an administrator session. Returns aggregate counters in Prometheus text format. See [Operations](operations.md) for the metric list and a scrape configuration.

## Sessions

### `POST /api/admin/bootstrap`

Creates the first administrator. Allowed only while the administrator table is empty, and only with `Authorization: Bearer <admin_token>` — a session cannot bootstrap itself.

```json
{"username":"admin","password":"<strong-password>"}
```

### `POST /api/auth/login`

```json
{"username":"admin","password":"..."}
```

Returns `{"ok":true,"role":"admin"}` and sets an HttpOnly, `SameSite=Lax` session cookie.

### `GET /api/auth/me`

Returns the current session and the CSRF token:

```json
{"authenticated":true,"username":"admin","role":"admin","expires_at":"2026-08-14T16:00:00Z","csrf_token":"..."}
```

### `POST /api/auth/logout`

Returns `{"ok":true}` and clears the cookie.

## Agent reporting

### `POST /api/metrics`

Requires `X-Agent-Token`. `report_id` is mandatory and must be globally unique — the controller deduplicates on it so that an agent retry cannot charge twice.

```json
{
  "node_id": "node-01",
  "timestamp": "2026-08-14T16:00:00Z",
  "report_id": "2f6c7b3b3c3b4a8b8f1c5c3c1b2a9d10",
  "interval_seconds": 60,
  "users": [
    {
      "username": "alice",
      "pid": 12345,
      "cpu_percent": 120.5,
      "memory_mb": 2048,
      "gpu_usage": [
        {"gpu_id": 0, "gpu_model": "NVIDIA A100-SXM4-80GB", "gpu_bus_id": "00000000:3B:00.0", "memory_mb": 4096}
      ]
    }
  ]
}
```

Response:

```json
{
  "actions": [
    {"type": "notify", "username": "alice", "message": "..."},
    {"type": "set_cpu_quota", "username": "alice", "cpu_quota_percent": 50, "reason": "..."}
  ]
}
```

`node_id` is a stable operator-chosen identifier. When a `(node_id, local_username)` mapping exists, the controller charges the mapped platform account, but actions are still addressed to the local username so the agent can apply them.

`interval_seconds` from the report takes precedence over the controller's `sample_interval_seconds` when converting samples to cost.

A report whose `timestamp` is more than `metrics_max_report_age_hours` old is rejected with `422`, and so is a replay (`"replay": true`, sent by an agent working through its backlog) without a valid RFC 3339 timestamp; a live report with a missing or invalid timestamp is accepted with the receive time. Do not retry a `422`: the record itself is the problem. Replays are recorded for usage only and return no actions. Processes of system accounts are dropped from a report and never billed.

A report may also carry a `health` object — time-sync state and offset, NFS mount reachability and latency, the number of D-state processes, the report backlog, kernel and NVIDIA driver versions, the NVIDIA Xid count, and local mount usage — and per-GPU `ecc_uncorrected`, `pcie_link_gen`, `pcie_link_gen_max`, `pcie_link_width`, and `pcie_link_width_max`. Agents that omit them still report normally; the controller keeps the last health snapshot it received.

### `GET /api/node/actions`

Requires `X-Agent-Token`. Returns pending actions for the calling node.

### `POST /api/node/actions/:id/result`

Requires `X-Agent-Token`, bound to `node_id`. Acknowledges a durable node account action (account creation, UID/GID alignment, or SSH key sync). Such actions carry an `action_token` that is valid for one delivery.

```json
{"node_id":"node-01","action_token":"<delivery token>","success":true,"error":""}
```

A receipt whose token has expired or been superseded returns `200` with `"accepted": false` and does not change the action. A delivery that is not acknowledged within its 60-second lease is offered again until the action's attempt limit is reached.

### Node action `sync_ssh_keys`

Updates the managed block of a local account's `~/.ssh/authorized_keys`. [Node agent](node-agent.md#managed-ssh-keys) describes what the agent checks on the node.

```json
{"type":"sync_ssh_keys","action_id":42,"action_token":"<delivery token>","username":"alice","ssh_public_keys":["ssh-ed25519 AAAA..."]}
```

`ssh_public_keys` holds every key the user has registered, as `type base64` without options or comments. An empty array removes the block; a missing field is an error. A node account has at most one unfinished sync, and a later one replaces its content. It is offered up to five times, and an offline node receives it when it comes back. While an account creation for the same account is unfinished, the sync waits, because provisioning rewrites the whole file. An agent that predates this action reports it as unknown, and the sync fails until that agent is upgraded.

### `GET /api/agent/ssh-notices?node_id=node-01`

Unread inbox messages of the accounts bound on the node, for [SSH login notices](node-agent.md#ssh-login-notices). Authentication is the same as for `/api/metrics`, and a per-node token can only ask for its own `node_id`. The request is read-only and also works on an HA standby.

```json
{
  "node_id": "node-01",
  "public_base_url": "https://gpu.example.com",
  "generated_at": "2026-12-22T10:00:00+08:00",
  "users": [
    {
      "local_username": "alice",
      "unread_count": 7,
      "has_realtime_channel": false,
      "has_notification_email": false,
      "notices": [
        {
          "id": 1024,
          "priority": "critical",
          "event_type": "user.process.killed",
          "title": "节点 node-01 终止了你的进程",
          "body": "节点：node-01\n进程：PID 482913",
          "link_path": "/user/balance",
          "created_at": "2026-12-22T09:30:00+08:00"
        }
      ]
    }
  ]
}
```

`users` lists only accounts with a binding on this node and unread messages; super administrators and bindings to missing platform accounts are left out. `notices` holds at most five, `critical` first and newest first within a priority, with `body` cut to 300 characters; the rest only count in `unread_count`. `has_realtime_channel` and `has_notification_email` mean the same as in the inbox response. `public_base_url` is empty when unset. The response also carries `banner` (omitted by older controllers): `enabled`, `title`, `theme`, `subtitle`, `ascii_art`, `policy_lines`, `skip_users`, and, during an active campaign with `show_holiday` on, a public `holiday` object (`name`, `discount_enabled`, `discount_rate`, `start_at`, `end_at`, `atmosphere_effect`). Auto-approval rules are never included. The response carries an `ETag` that ignores `generated_at`, and a matching `If-None-Match` answers `304`. Titles and bodies can contain text written by other users, so strip control characters before printing them to a terminal, as the agent does.

## User endpoints

### `GET /api/users/:username/balance`

Requires `admin_token`, an agent token, an administrator session, or the named user's own session. Returns `404` when the user does not exist — this endpoint does not create users.

```json
{
  "username": "alice",
  "balance": 80.0,
  "general_balance": 80.0,
  "carryover_balance": 20.0,
  "topup_balance": 0.0,
  "exclusive_balance": 0.0,
  "total_balance": 100.0,
  "status": "warning",
  "warning_threshold_points": 100,
  "limited_threshold_points": 3,
  "monthly_max_overdraft_limit": 0,
  "current_overdraft_points": 0,
  "overdraft_exceeded": false,
  "manual_blocked": false
}
```

### `GET /api/users/:username/usage`

Same authentication. `limit` defaults to 200, maximum 5000.

```json
{"records":[{"node_id":"node-01","username":"alice","timestamp":"2026-08-14T16:00:00Z","cpu_percent":120.5,"memory_mb":2048,"gpu_usage":"[]","cost":0.6}]}
```

### `POST /api/users/:username/recharge`

Requires `admin_token`, an administrator session, or a power-user session holding the `manage_platform_users` permission bit.

```json
{"amount": 100, "method": "admin"}
```

A positive amount is credited to the non-expiring top-up pool, after first repaying any debt in the general balance; a negative amount corrects the general balance. Amounts are rounded to four decimal places. The points administration routes (`/api/admin/points/adjust`, `/batch-grant`, `/batch-adjust-users`, `/batch-set-users`) accept `"scope": "topup"` next to `general`, `carryover`, and `node_exclusive`; the default stays `general`.

### Session-scoped user routes

All require a session cookie: `GET /api/user/me`, `/me/balance`, `/me/usage`, `/me/points-increments`, `/me/profile`, `/me/profile-change-requests`, `/accounts`, `/requests`.

`GET /api/user/nodes/live` returns the caller's bound nodes for **My Nodes**. Each node carries `ssh_host`, the shared SSH host from Setup (empty when none is set), and `ssh_port`: the node ID when it is a number from 1 to 65535, otherwise `22` — the same convention account provisioning uses. The page builds **Copy SSH** and **Export SSH Config** from these two fields.

### `/api/user/gpu-watches`

Free GPU alerts of the signed-in user.

| Route | Purpose |
| --- | --- |
| `GET /api/user/gpu-watches` | `watches`: active alerts and those triggered in the last 7 days; also `active_count`, `max_active`, and `notify_channel_count`, the user's enabled channels subscribed to the event plus browsers with notifications on |
| `POST /api/user/gpu-watches` | Add an alert |
| `DELETE /api/user/gpu-watches/:id` | Cancel an active alert (`"result":"cancelled"`) or remove a triggered one (`"removed"`) |

```json
{"target_type":"node","target_value":"node-01","min_free_gpus":2}
```

`target_type` is `node` or `gpu_model`. An alert covers only nodes the user is bound to, and a model alert must be met on a single node. A GPU is free when it has no compute process and less than 5% of its memory is in use; GPUs hidden from the user, or exclusively assigned to someone else, are not counted. When two consecutive live reports meet the condition, the alert becomes `triggered` and `user.gpu.available` is written to the user's inbox and sent once to their browsers and subscribed channels. The count of consecutive reports is kept in controller memory and starts again after a restart. An HA standby does not evaluate alerts.

A failed request carries a `reason`: `gpu_watch_duplicate` or `gpu_watch_limit_reached` (five active alerts) with `409`; `node_not_mapped` or `gpu_watch_role_unsupported` (administrators receive no personal events) with `403`; `invalid_target_type`, `invalid_min_free_gpus`, `gpu_model_not_found`, or `node_gpu_unknown` with `400`.

### `/api/user/ssh-keys`

SSH public keys of the signed-in user.

| Route | Purpose |
| --- | --- |
| `GET /api/user/ssh-keys` | `keys`, `max_keys`, and `targets`: the sync state of each bound node account |
| `POST /api/user/ssh-keys` | Add a key; `"sync": true` also syncs every bound account |
| `DELETE /api/user/ssh-keys/:id` | Delete a key; `?sync=1` also syncs every bound account |
| `POST /api/user/ssh-keys/sync` | Sync every bound account, or only those on `node_ids`; `queued` is the number of accounts |

```json
{"label":"laptop","public_key":"ssh-ed25519 AAAA... me@laptop","sync":true}
```

A key must be one OpenSSH line: Ed25519, ECDSA P-256/384/521, FIDO (`sk-`), or RSA with at least 2048 bits. Private keys, several lines, options such as `command=`, SSH certificates, and DSA keys are refused with `400`; a duplicate key or an eleventh key with `409`. The `state` of a target is `never` (no successful sync yet), `queued`, `synced`, `outdated` (the keys changed, or the account was provisioned again, after the last sync), or `failed` with `last_error`. `key_count` is the number of managed keys on the node as of the last successful sync. Deleting a platform account deletes its keys, and restoring the account does not bring them back.

### `/api/user/notifications/inbox`

Every notification to an account (`user.*` events, except announcements) is one row, whether or not the user has channels. Read messages are kept for 90 days and at most 500 per user, pruned daily at 04:40 Beijing time.

| Route | Purpose |
| --- | --- |
| `GET /api/user/notifications/inbox` | `limit` (default 20, maximum 100) and `offset` (maximum 500). Returns `items`, `total`, `unread_count`, `unread_critical` (up to five unread critical messages whose banner is still open), `has_realtime_channel`, `email_fallback` (the lowest priority that is emailed, or `off`), `has_notification_email`, `notification_email`, `notification_email_verified_at`, and `notification_sender_email` (empty when the platform cannot send mail) |
| `POST /api/user/notifications/inbox/read` | `{"ids":[1,2]}` (at most 200) or `{"all":true,"up_to_id":120}`, which leaves newer messages unread. Returns `updated` and `unread_count` |
| `POST /api/user/notifications/inbox/dismiss-banner` | Same request and response; closes the critical banner without marking messages read |

Each item carries `id`, `event_type`, `event_label`, `priority`, `title`, `body`, `link_path`, `data`, `read_at`, `dismissed_at`, and `created_at`.

### `/api/user/notifications/preferences`

`GET` returns `preferences` (`points_low_threshold`, `email_fallback_enabled`, `email_fallback_min_priority`, `notification_email`, `notification_email_verified_at`, …), `email_fallback` (`email`, the address mail actually goes to; `smtp_configured`; `effective`), and `notification_sender_email`. `PUT` changes only the fields given and returns the same. `email_fallback_min_priority` is `critical`, `high` (default), `normal` (set when a notification email is first bound), or `off`.

Email fallback: when an inbox message has no real-time channel — an enabled personal channel subscribed to its event, or a browser subscription — or every real-time delivery fails, and its priority reaches the setting, it is mailed to the verified notification email, or else the registration email. It waits 30 seconds; messages of one account that are due together are merged (at most 20), and at most 10 such emails go out per account per 24 hours. A message already read, an account without an address, or a platform without SMTP is skipped, and events that send their own email (balance alerts, account provisioning) are not mailed twice.

### `/api/user/notifications/email`

A regular or power user's own notification address, of any domain, used once the emailed code is entered. It only affects notification mail; the registration email is unchanged. Super administrators get `403`.

| Route | Purpose |
| --- | --- |
| `POST .../email/send-code` | `{"email":"name@example.com"}`. Sends a 6-digit code; returns `email` (normalised), `sender_email`, and `expires_in_seconds` (600). One per 60 seconds and five per hour per user, failures included, otherwise `429` with `retry_after_seconds` |
| `POST .../email/verify` | `{"email":"name@example.com","code":"123456"}`, checked against the newest unused code for that address; five wrong attempts lock it. Binds or replaces the address and returns the preferences. On first binding, `email_fallback_min_priority` moves from the default `high` to `normal`; `critical`, `off`, and later changes of address leave it alone |
| `DELETE .../email` | Unbind and void unused codes; succeeds when nothing is bound |
| `POST .../email/test` | Send a test mail to the bound address, once per 30 seconds; returns `email` and `sender_email` |

A failure carries a `reason`: `invalid_email`, `invalid_code`, `code_not_found`, `code_expired`, `code_locked`, `code_mismatch`, `email_not_bound`, or `send_failed` (`400`), `rate_limited` (`429`), or `smtp_not_configured` (`503`). Codes are stored only as SHA-256 hashes, for 24 hours.

### Notification channels

`/api/user/notifications/channels` holds a user's personal channels (regular users may create three). `/api/admin/notifications/channels` holds administrator channels, for administrators and power users with the permission. `GET` lists, `POST` adds, `PUT /:id` changes, `DELETE /:id` removes, and `POST /:id/test` sends a test. The `config` fields depend on `channel_type`; fields marked \* are secrets, returned only as `has_<field>` and `<field>_mask`, and left unchanged when sent empty.

| `channel_type` | `config` fields |
| --- | --- |
| `telegram` | `bot_token`\*, `chat_id`, `message_thread_id`, `api_base_url` |
| `bark` | `device_key`\*, `server_url`, `group`, `sound`, `level` |
| `webhook` | `url`, `secret`\*, `headers`; requests carry `X-Bursar-Event`, `X-Bursar-Priority`, and, with a secret, `X-Bursar-Signature` |
| `wecom` | `webhook_url`\* |
| `feishu` | `webhook_url`\*, `secret`\* (signature verification) |
| `dingtalk` | `webhook_url`\*, `secret`\* (signing) |
| `pushplus` | `token`\*, `topic` (group code) |
| `serverchan` | `send_key`\* (Turbo) |
| `ntfy` | `topic`, `server_url` (default `https://ntfy.sh`), `token`\* |

Addresses must be public; [Notifications](admin-guide.md#notifications) lists the rules. They are checked when saved and again, resolving every IP, when sent. Silent delivery during quiet hours works for Telegram, Bark, and ntfy; a generic webhook receives `priority=low`.

### `/api/user/notifications/web-push`

Standard Web Push: payloads are encrypted per RFC 8291 (`aes128gcm`) and requests signed with VAPID (ES256). Keys are generated on first use and kept in `app_settings`; replacing them invalidates every subscription.

| Route | Purpose |
| --- | --- |
| `GET .../web-push/vapid-key` | `public_key`, the browser's `applicationServerKey` |
| `GET .../web-push/subscriptions` | `subscriptions` (`id`, `endpoint_hash`, `service`, `user_agent`, `enabled`, `last_error`, `last_success_at`, `created_at`, `updated_at`) and `max_subscriptions` (10); endpoints and keys are never returned, and `endpoint_hash` is the endpoint's SHA-256 |
| `POST .../web-push/subscriptions` | The browser's `PushSubscription.toJSON()`; the same endpoint again updates it. Super administrators get `403` |
| `DELETE .../web-push/subscriptions/:id` | Remove a browser |
| `POST .../web-push/test` | `{"id":1}` for one browser, or all enabled ones; returns `sent` and `results`. Once per 15 seconds, shared with channel tests (`429`) |

A subscription answered with `404` or `410` is disabled and deleted 90 days later. Undelivered pushes are held for 24 hours. Low-priority messages always arrive silently, and all but critical ones from 23:00 to 08:00 Beijing time.

## Registration and account binding

These three routes require a session cookie. The requesting account is taken from the session, never from the body — a `billing_username` field in the request is ignored and overwritten.

### `POST /api/user/requests/bind`

Declares existing node accounts for review. At most 200 items per request.

```json
{
  "items": [
    {"node_id": "node-01", "local_username": "alice"},
    {"node_id": "node-05", "local_username": "alice2"}
  ],
  "message": "optional note"
}
```

### `POST /api/user/requests/open`

Requests a new account on a node. An empty `node_id` or `local_username` becomes `待分配` ("to be assigned"), so a user who does not yet know which node they need can still file the request. `message` is validated as the justification.

```json
{"node_id":"node-01","local_username":"alice","message":"reason for the request"}
```

### `GET /api/user/requests`

Returns the caller's own requests. `limit` defaults to 200, maximum 5000.

### `POST /api/admin/requests/:id/approve` and `/reject`

Requires the review permission. Approving a `bind` request writes `user_node_accounts`, which drives both billing attribution and SSH login validation. `/reopen` and `/batch-review` are also available, and `POST /api/admin/registration-requests/:id/approve` and `/reject` handle new-account registrations.

`POST /api/admin/registration-requests/:id/ignore` sets a pending registration aside without creating an account or sending mail, and frees its username, email, and student ID. The body is optional: `{"reason":"spam"}`. Ignoring it again returns the stored request; a request that was already approved or returned answers `409`.

## Node registry

These routes require `X-Agent-Token` and should be reached over the internal listener.

| Route | Purpose |
| --- | --- |
| `GET /api/registry/nodes/:node_id/users.txt` | Registered local usernames for the node, one per line |
| `GET /api/registry/nodes/:node_id/blocked.txt` | Denied local usernames |
| `GET /api/registry/nodes/:node_id/exempt.txt` | Exempt local usernames |
| `GET /api/registry/nodes/:node_id/guard-state` | Current SSH guard state |
| `GET /api/registry/resolve?node_id=&local_username=` | Resolve a local account to its platform account |

### `POST /api/registry/bind-claim`

Authenticated by a one-time bind challenge token in the body, not by an agent token, because the caller is a user process on a node.

```json
{"token":"<challenge-token>","node_id":"node-01","local_username":"alice"}
```

## Administrator endpoints

### Pricing

```http
POST /api/admin/prices
```

```json
{"gpu_model":"RTX 3090","price_per_minute":0.2}
```

CPU billing uses the reserved model name `CPU_CORE`, priced per core-minute (100% CPU ≈ 1 core). Applying `set_cpu_quota` requires systemd `CPUQuota` or a writable cgroup on the node, with the agent running as root.

### Usage audit

| Route | Purpose |
| --- | --- |
| `GET /api/admin/usage` | Usage records, kill records, and per-account audit rows (`audit_cases`). Filters: `billing_username`, `local_username`, `unregistered_only=1`, `from`, `to`, `limit` (default 200, max 5000); `include_records=0` skips the raw usage records |
| `GET /api/admin/usage/export.csv` | CSV export. Adds `from`, `to`, `limit` (default 20000, max 200000) |
| `GET /api/admin/usage/days` | Dates that have records, with row counts and estimated CSV size |
| `GET /api/admin/usage/range-estimate` | Row count and size for a date range, before exporting or deleting |
| `POST /api/admin/usage/delete-range` | Irreversibly deletes `usage_records` in a range |
| `GET /api/admin/usage/capacity-trend` | GPU utilisation and capacity by day, GPU model, and node; see [Capacity trend](#capacity-trend) |
| `GET`/`POST /api/admin/usage/retention` | Read or set process-sample retention (`retention_days`, 0–3650; `0` keeps everything). A setting of N days keeps the trailing N×24 hours; the response reports the stored samples, the oldest one, and how many the window would delete |

Delete request and response:

```json
{"from":"2026-08-01","to":"2026-08-03","billing_username":"alice","unregistered_only":false,"confirm":true}
```

```json
{"ok":true,"records_before":1200,"deleted_records":1200}
```

### Capacity trend

`GET /api/admin/usage/capacity-trend` requires a super administrator. `days` defaults to 30 and is clamped to 1–90. The range is made of whole days in Beijing time and ends on the last aggregated day, normally yesterday. Days before aggregation began are left out, so `days` in the response can be smaller than `requested_days`. The response also carries `from`, `to`, `generated_at`, and:

- `summary`: `node_count`, `gpu_count`, `capacity_gpu_hours` (current GPUs × 24 × `days`), `active_gpu_hours`, `utilization_pct`, `active_users` (accounts with usage, including unmapped local accounts), and `points_consumed`;
- `by_node`: the same measures per node, with `node_name` (the reported hostname), `gpu_model`, `idle_pct`, `peak_day`, and `peak_gpu_hours`;
- `by_model`: node and GPU counts, capacity, GPU-hours used, utilisation, and points per GPU model;
- `daily`: GPU-hours used, capacity, utilisation, active users, and points per day.

`active_gpu_hours` is the time a GPU has a compute process on it, counted once however many processes share the GPU, so it differs from the per-process `gpu_hours` of the monthly bill. `utilization_pct` and `idle_pct` are `null` where there is no GPU capacity. `format=csv` exports one row per node, and the export is audited.

The controller aggregates `usage_records` into `node_gpu_daily_usage` about two minutes after startup and then checks every hour. It fills in missing days, as far back as the raw samples reach, and recomputes the last eight days once a day so that replayed reports are included. An HA standby does not aggregate.

### Nodes

`GET /api/admin/nodes` returns reporting state — last seen, GPU and CPU process counts, cost from the latest report. `limit` defaults to 200, maximum 2000.

Per-node routes cover detail, price, CPU limits, memory limits, GPU visibility, disk quota, SSH exclusivity, view access, points interception, and security events.

`POST /api/admin/nodes/:id/gpu-visibility` restricts a local user to `gpu_indices`, or hides every GPU with `deny_all`. `DELETE` on the same route removes the restriction.

```json
{"local_username":"alice","gpu_indices":[0,1],"reason":"..."}
```

```json
{"local_username":"alice","deny_all":true,"reason":"..."}
```

`POST /api/admin/nodes/:id/ssh-guard` turns the SSH guard on or off with `{"enabled": true}`. Turning it on also disconnects the node's current SSH sessions unless the body sets `"kick_ssh_all": false`; new logins are checked immediately either way.

`GET /api/admin/users/graduation-due/export.csv` exports users whose expected graduation month has been reached, one row per node account: `username`, `real_name`, `student_id`, `expected_graduation`, `overdue_months`, `platform_uid`, `node_id`, `local_username`, `node_uid`, `node_primary_gid`, `shared_node_dir`, `shared_cluster_dir`. It requires the platform-users permission.

`GET /api/admin/stats/daily` returns per-day activity for the operations dashboard, limited to the nodes the caller may view. `from` and `to` accept RFC 3339 or `YYYY-MM-DD` (a date-only `to` is inclusive); the default range is the last 30 days. Every statistics route rejects a range longer than 1,830 days.

### Rack power

All routes require a super administrator.

| Route | Purpose |
| --- | --- |
| `GET /api/admin/power-racks` | Racks, slot assignments, live GPU power, and configuration issues |
| `POST /api/admin/power-racks` | Create or update a rack (`rack_code`, `name`, `capacity_w`, `slot_count`, `location`, `note`, `sort_order`) |
| `DELETE /api/admin/power-racks/:code` | Delete a rack and its slot assignments |
| `POST /api/admin/power-racks/:code/nodes` | Place a node in a slot (`node_id`, `slot_number`, `allocated_power_w`, `device_label`, `note`) |
| `DELETE /api/admin/power-racks/:code/nodes/:node_id` | Remove a node from the rack |

### Cluster health

All routes require a super administrator. They report facts and draw no conclusions.

| Route | Purpose |
| --- | --- |
| `GET /api/admin/cluster/doctor` | Per-node facts: online state and report age, agent, kernel, and NVIDIA driver versions, expected and reported GPU counts, ECC errors, maximum temperature, PCIe width downgrades, Xid count, time sync, NFS mounts, D-state processes, report backlog, and root and fullest mount usage. Fields a node did not report are `null`; `gpu_alert` holds the alert thresholds |
| `POST /api/admin/cluster/doctor/:node_id/gpu-baseline` | Set a node's expected GPU count to the GPUs it reports now, after a GPU has been removed for good. `409` when `gpu_expected_counts` pins the node, `404` when the node has no monitoring data |
| `GET /api/admin/storage/overview` | Every local mount on every node, fullest first, and per-account `home_used_gb` and `quota_used_gb` merged under the bound platform account. Agents without per-mount data fall back to the `/`, `/home`, and `/mnt` totals, flagged `legacy` |
| `GET /api/admin/gpu/idle-processes` | Processes tracked as holding GPU memory on an idle GPU, with idle time and reminder state, plus the idle-tracking `config` |

The expected GPU count is the most GPUs a node has ever reported, unless `gpu_expected_counts` pins it; `gpu_expected_source` is `observed` or `config`. Related notifications: `gpu.hardware.alert`, `disk.usage.alert`, and `gpu.idle.escalated` for super administrators, and `user.gpu.idle_reminder` for the platform user bound to the process.

### Audit trail

`GET /api/admin/audit-logs` requires a super administrator and lists recorded operations, newest first. Filters: `actor`, `action` (a full action such as `points.adjust`, or a group prefix such as `points`), `target_type`, `status` (`ok`, `error`, or `denied`), `q` (matches target, summary, actor, action, error, and client IP), `from` and `to` (RFC 3339 or `YYYY-MM-DD`; a date-only `to` is inclusive), `limit` (default 100, maximum 500), and `offset`. The response carries `logs`, `total`, the `actions` catalogue, and the known `actors`. `format=csv` exports up to 20,000 rows; a text cell that starts with a formula character such as `=`, `+`, `-`, or `@` gets a leading quote, and the export is itself audited.

The controller records the changing routes under `/api/admin` that `adminAuditRouteTable` in `controller/audit_log.go` lists — Setup, points, SSH lists and guard, node actions and limits, accounts, notification channels, HA, and platform users among them — plus `POST /api/users/:username/recharge` and several CSV exports, whether the request succeeds, fails, or is refused for lack of permission. Request parameters are stored in `after_json` with passwords, tokens, private keys, and extraction codes replaced by `[redacted]` and webhook URLs cut to their host. A failed audit write never fails the request.

### SSH guard dry run

`GET /api/admin/ssh-guard/dry-run` requires a super administrator and changes nothing. With `days` from 1 to 90 (default 30), it evaluates every node as if its SSH guard were enforced — exemptions first, then the deny list, then the allow list the node downloads as `users.txt` — and returns:

- `nodes`: per-node policy and counts, with `recent_auth_failures` and `guard_state_fetched_at` — the node's agent `401`s and its last successful policy download, both held in controller memory for the past hour;
- `would_impact_now`: accounts active in the node's latest report (an SSH session or a process) that would be disconnected;
- `would_refuse_next_login`: accounts that logged in or used the node within `days` days and would be refused at their next login.

Each account row carries `reason`: `not_in_allowlist`, `in_denylist`, or `exclusive_other`.

### Monthly billing report

`GET /api/admin/billing/monthly-report` requires a super administrator. `month` is `YYYY-MM` (default the current Beijing month; future months are rejected). The response carries `month`, `from`, `to`, `totals`, `budget_alert_ratio`, and one row per account: `gpu_hours` (GPU process hours from the daily usage summaries), `points_spent`, `monthly_grant` (from the current monthly configuration; regular users only), `spent_ratio`, `points_granted` (this month's positive points records other than the monthly reset and carryover), `current_balance` (general + carryover + top-up, as of now), `exclusive_balance`, `top_node_type`, and `node_count`. `format=csv` exports the report, and the export is audited.

Related notification: `user.points.budget_alert`, sent once per account per month to the user's inbox and channels when points used reach `budget_alert_ratio` × the monthly grant.

### Announcements

Publishing and deleting (`POST /api/admin/announcements`, `DELETE /api/admin/announcements/:id`) and the routes below require a super administrator. `GET /api/announcements` lists pinned announcements first, then by `sort_order` (higher first), then newest first.

| Route | Purpose |
| --- | --- |
| `PATCH /api/admin/announcements/:id` | Change any of `title`, `content`, `pinned`, and `sort_order` (-1,000,000 to 1,000,000); omitted fields stay. Returns the updated `announcement`. Nobody is notified |
| `POST /api/admin/announcements/reorder` | `{"announcement_ids":[3,1,2]}`: the listed announcements exchange places within their own group (pinned or not), unlisted ones keep theirs, and every `sort_order` is renumbered. Returns the full order as `announcement_ids`; `400` for duplicates and `404` for an unknown ID, changing nothing |

### Mail settings

`/api/admin/mail/settings` and `/api/admin/mail/test` require a super administrator.

- `GET /api/admin/mail/settings`: the primary server (`smtp_host`, `smtp_port`, `smtp_user`, `smtp_password_set`, `from_email`, `from_name`), `points_warning_email_threshold`, and the backup server (`backup_smtp_enabled`, `backup_smtp_mode`, `backup_smtp_host`, `backup_smtp_port`, `backup_smtp_user`, `backup_smtp_pass_set`, `backup_from_email`, `backup_from_name`). Passwords are never returned.
- `POST /api/admin/mail/settings`: the same fields, with passwords as `smtp_pass` and `backup_smtp_pass`, written only when `update_pass` or `update_backup_pass` is `true`. Omitted backup fields keep their values; an empty `backup_from_email` uses `backup_smtp_user`, and an empty `backup_from_name` uses `from_name`. `backup_smtp_mode` is `fallback` (default: primary, then backup) or `notifications_first` (backup first for notification mail only).
- `POST /api/admin/mail/test`: `{"username":"alice","channel":"backup"}` mails that account's registration address. `channel` `primary` (default) or `backup` uses only that server, and the backup need not be enabled; `auto` sends like any other mail. Returns `email` and `channel`.

### HA and backup

| Route | Purpose |
| --- | --- |
| `GET /api/admin/ha/status` | Primary/standby reachability, digest comparison, consistency |
| `GET`/`POST /api/admin/ha/sync/config` | Synchronisation configuration |
| `GET /api/admin/ha/sync/runs` | Synchronisation history with per-step results |
| `POST /api/admin/ha/sync/now` | Trigger a sync; `direction` is `primary_to_standby` or `standby_to_primary` |
| `POST /api/admin/ha/failover/activate` | Standby only; primary returns `409`. Body must be `{"confirm":"ACTIVATE_STANDBY"}` |
| `GET /api/admin/backup/status` | Latest snapshot and restore-drill state |

Sync configuration:

```json
{
  "enabled": true,
  "interval_days": 1,
  "start_hour": 3,
  "dr_host": "192.0.2.20",
  "dr_ssh_user": "gpuops",
  "dr_ssh_port": 22,
  "dr_key_file": "/etc/gpu-ops/standby_ed25519",
  "dr_controller_port": 8080,
  "primary_host": "192.0.2.10",
  "primary_controller_port": 8080,
  "script_path": "/opt/gpu-ops/scripts/ha_sync_worker.sh",
  "sync_web_dist": true,
  "sync_database": true,
  "auto_failover": true
}
```

`GET /api/admin/backup/status` reports `ready=true` only when a successful backup exists within 36 hours and a successful isolated restore drill within 8 days.

## Fun endpoints

All routes below are optional features and can be switched off independently.

### Holiday campaigns

- `GET /api/user/holiday-active` (signed-in user): the currently active campaign, with `active` and `campaign` (`name`, `preset_key`, `start_at`, `end_at`, `discount_enabled`, `discount_rate`, `atmosphere_effect` with `auto` already resolved). `active` is `false` and `campaign` is `null` when nothing is active or the campaign has neither a discount nor an effect.
- `GET /api/admin/holidays` (super administrator): `holiday_mode_enabled`, `active_campaign`, `campaigns` (newest start first), and `presets` (each preset's next window: `key`, `name`, `group`, `start_at`, `end_at`, `discount_rate`, `atmosphere_effect`).
- `PUT /api/admin/holidays/settings`: `{"holiday_mode_enabled":false}`. The master switch lives in `app_settings` and defaults to `true`.
- `POST /api/admin/holidays/campaigns`, `PUT /api/admin/holidays/campaigns/:id` (partial update), `DELETE /api/admin/holidays/campaigns/:id`. Campaign fields: `name` (required, max 60 characters), `preset_key`, `start_at`, `end_at` (RFC 3339 or Beijing time `YYYY-MM-DD HH:MM:SS`, at most 366 days), `enabled`, `discount_enabled`, `discount_rate` (0–1, default 0.5, `0` is free), `auto_approve_points_requests`, `auto_approve_max_amount` (per request, `0` unlimited), `atmosphere_effect` (`auto`, `none`, `snow`, `lantern_fireworks`, `confetti`, `petals`, `matrix`, `halloween`, `moonlight`, `fireflies`), and `note` (max 500 characters, admin only).
- `GET /api/admin/holidays/campaigns/:id/audit`: `campaign`, `summary` (`request_count`, `unique_users`, `approved_points`, `users`, `usage_from`, `usage_to`, `billed_cost`, `estimated_saved`), and `requests` (auto-approved points requests).

Errors: `invalid_name`, `invalid_preset`, `invalid_window`, `invalid_discount_rate`, `invalid_max_amount`, `invalid_effect`, `invalid_note` (400); `holiday_campaign_overlap`, `holiday_campaign_summarized` (409); `not_found` (404).

Auto-approval applies only to general points requests: `reviewed_by` is `system:holiday`, `review_note` is `节假日自动审批：<campaign> (#<id>)`, and the credit method is `points_holiday_temp`. Super administrators see those fields; users and power users see an empty `reviewed_by` and `临时假期积分：<campaign>`. Related notification: `holiday.summary` (super administrators only, default priority `normal`), sent once per campaign about a minute after it ends; an HA standby does not send it.

### Annual review

- `GET /api/user/annual-review/status` and `GET /api/user/annual-review` (signed-in user): whether the feature is open for the configured year, and the caller's own report (usage hours, points, active days, streak, busiest day, hourly activity, persona, top node and GPU model, GPU-hours percentile). Returns `403 annual_review_disabled` when closed.
- `GET /api/admin/annual-review/settings`, `PUT /api/admin/annual-review/settings` (super administrator): `enabled`, `year` (2020 onward), `greeting` (max 200 characters).
- `GET /api/admin/annual-review/preview` (super administrator): computes the selected year for `username` (defaults to the caller) without changing settings; an unknown username reports that the account does not exist.

### Dynamic SSH banner

- `GET /api/admin/ssh-banner/settings`, `PUT /api/admin/ssh-banner/settings` (super administrator): `enabled`, `title` (default `Bursar`), `theme` (`cyan`, `pink`, `festive`, `emerald`, `amber`, `violet`), `subtitle`, `ascii_art` (max 12 lines × 72 columns), `policy_lines` (max 20), `show_holiday`, and `skip_users` (default empty). `PUT` changes only the fields present in the request. The banner is disabled by default.

## Error responses

| Status | Body | Meaning |
| --- | --- | --- |
| `400` | `{"error":"..."}` | Malformed request or invalid parameter |
| `401` | `{"error":"unauthorized"}` | Missing or invalid credential |
| `403` | `{"error":"forbidden"}` | Authenticated but lacking the required permission |
| `403` | `{"error":"csrf_required"}` | Session request without a matching `X-CSRF-Token` |
| `404` | `{"error":"..."}` | Resource does not exist |
| `409` | `{"error":"..."}` | Conflicting state, such as failover on a primary |
| `422` | `{"error":"..."}` | The request is well-formed but cannot be accepted, such as an agent report older than `metrics_max_report_age_hours` |
| `503` | `{"ok":false,"database":false}` | Readiness failure |
