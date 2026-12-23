# Changelog

**English** | [简体中文](CHANGELOG.zh-CN.md)

Notable changes are recorded here. Releases follow [Semantic Versioning](https://semver.org/); GitHub Releases and their Git tags are the authoritative release artifacts.

## [Unreleased]

### Added

- **Cluster health** — Cluster overview gains **Health**, **Storage**, and **Idle GPUs** tabs for super administrators. The agent reports a cached health snapshot (time sync, NFS reachability, D-state processes, report backlog, kernel and driver versions, Xid count, local mounts; `HEALTH_REFRESH_SECONDS`) and per-GPU ECC and PCIe link fields. The controller keeps the snapshot and each node's expected GPU count (migration `0096`) and serves `/api/admin/cluster/doctor`, `/api/admin/storage/overview`, and `/api/admin/gpu/idle-processes`.
- **Health notifications** — `gpu.hardware.alert` (fewer GPUs than expected, uncorrectable ECC errors, over-temperature), `disk.usage.alert` (warning and critical mount usage), `gpu.idle.escalated`, and the user-facing `user.gpu.idle_reminder`, which reminds the owner of a process holding memory on an idle GPU and never ends it. Thresholds are the new `gpu_alert_*`, `gpu_expected_counts`, `disk_usage_*`, and `gpu_idle_*` settings.
- **Audit trail** — changes made by administrators and power users, including Setup, recharges, and CSV exports, are recorded in `admin_audit_logs` (migration `0097`) with secrets redacted, whether they succeed, fail, or are denied. Cluster overview → **Audit** filters and exports them (`GET /api/admin/audit-logs`).
- **SSH guard dry run** — SSH lists → **Dry Run** shows, per node, who would be disconnected now or refused at next login if the SSH guard were enforced, with recent agent `401`s and policy downloads (`GET /api/admin/ssh-guard/dry-run`).
- **Monthly billing** — Points management → **Monthly Bill** lists each account's GPU process hours, points used and granted, and balances for a month, with CSV export (`GET /api/admin/billing/monthly-report`), plus a once-a-month `user.points.budget_alert` when points used reach `budget_alert_ratio` (default `0.8`) of the monthly grant.
- **SSH config export** — **My Nodes** exports `~/.ssh/config` entries built from the shared SSH host and each node's port; `/api/user/nodes/live` now returns `ssh_port`.
- **Free GPU alerts** — **My Nodes** → **Free GPU Alerts** watches a bound node or a GPU model for a number of free GPUs and sends one `user.gpu.available` notification once two consecutive reports meet it (`/api/user/gpu-watches`, migration `0098`).
- **SSH public keys** — **Node accounts** → **SSH Public Keys** keeps up to ten public keys per user and syncs them to the bound node accounts through a durable `sync_ssh_keys` action (`/api/user/ssh-keys`, migration `0098`). The agent rewrites only a marked block of `authorized_keys`, and refuses symbolic links, hard links, and files that belong to someone else.
- **Capacity trend** — Process audit → **Capacity Trend** shows GPU utilisation, GPU-hours used, capacity, active users, and points by day, GPU model, and node, with CSV export (`GET /api/admin/usage/capacity-trend`). The controller aggregates GPU-hours per node and day in the background (migration `0099`).
- **Notification inbox** — every notification to a user (announcements excepted) is kept in a personal inbox with an unread badge, a banner for critical messages, and read messages kept for 90 days, whether or not the user has channels (migration `0101`).
- **Email fallback** — a message that no channel or browser can deliver is emailed when its priority reaches the user's setting, merged per user (up to 20 in one mail, at most 10 mails a day).
- **Notification email** — users bind an address of their own with a 6-digit code, and the binding page and mails ask them to allow-list the sender (migration `0102`).
- **Backup SMTP server** — takes over when the primary cannot send, with an optional **Notifications first** mode and a test mail for each server.
- **More notification channels** — WeCom, Feishu, DingTalk, PushPlus, ServerChan, and ntfy join Telegram, Bark, and webhooks.
- **Browser notifications** — Web Push (VAPID, RFC 8291), turned on per browser.
- **SSH login notices** — nodes list unread messages in a colored, closed-border banner at SSH login (`GET /api/agent/ssh-notices`); set `public_base_url` to add a link to the console.
- **Announcement management** — pin, reorder, and edit announcements (`PATCH /api/admin/announcements/:id`, `POST /api/admin/announcements/reorder`, migration `0103`).
- **Fun: holiday campaigns** — the new **Fun** workspace (`/admin/fun?tab=holidays`, super administrators) schedules holiday campaigns that apply one multiplier to GPU and CPU charges, optionally auto-approve general points requests (recorded as temporary holiday points), and play a page effect for users. 29 presets, overlap checks, a master switch, an audit drawer, and a one-time `holiday.summary` notification when a campaign ends (migration `0104`).
- **Fun: annual review** — an optional personal year-in-review page (`/user/annual-review`) with usage hours, points, active days, streaks, hourly activity, top node and GPU model, and a schedule persona, plus an animated showcase, a keepsake card, and an admin preview panel (`/api/user/annual-review`, `/api/admin/annual-review/*`).
- **Fun: dynamic SSH banner** — a cluster-level SSH login banner configured under `/admin/fun?tab=ssh-banner` (title, subtitle, six color themes, ASCII art presets, usage reminders, holiday emblem, skip list). When a user has unread personal notices, the cluster banner and notices share one single box with a clear `主机 | 用户 | 时间` footer; legacy static banners are taken over only when `SSH_NOTICES_LEGACY_BANNER` is explicitly set.

### Changed

- **Copy SSH** on **My Nodes** adds `-p <port>` when a node's port is not 22.
- The controller compresses text and JSON responses with gzip, lets browsers cache the hashed files under `/static` for a year, and has `index.html` revalidated on every load, so a new release appears after a normal refresh.
- Pages that poll cluster-wide data share one database read for up to 3 seconds (5 seconds for per-account storage usage). Any change made under `/api/admin` clears the cache, and permissions are still checked on every request.
- Usage queries for a single account use a new index (migration `0100`). The platform user list takes its usage totals from the daily summaries, so they no longer shrink when old samples are pruned.
- The notification worker backs off from 5 to 30 seconds between polls while idle, and wakes up as soon as a notification is queued, including low-balance notifications.
- The Web UI bundles only the Element Plus components it uses, and loads MathJax only on pages that render Markdown.
- The node agent collects with less overhead: one `ps` call for login sessions instead of three, one `lastlog` read for all accounts instead of one per account, and `/proc/stat` no longer reread for every process.
- Personal notices no longer need a channel: budget alerts and other reminders reach the inbox, and free GPU alerts count browsers with notifications on.
- Users whose real name has no Chinese characters get the common notifications, fallback email, and SSH login notices in English.
- Low-balance email goes to the user's notification email when one is bound.
- The notification, mail, and announcement pages are redesigned.

### Fixed

- Plain primary buttons no longer show blue text on a blue background.
- `high_cpu_load` security events name only the users that actually carry the load and store their top processes, instead of the ten busiest users on the node; GPU ECC and over-temperature alerts name only the processes on the affected GPU.
- Processes terminated for overdraft are now recorded and notify their owner.
- Outgoing mail carries `Date` and `Message-ID` headers and encodes Chinese subjects and sender names (RFC 5322, RFC 2047), and an unresponsive SMTP server times out instead of blocking the sender.
- Saving first-run Setup with mail enabled no longer resets the low-balance warning threshold to `0`, which turned the alert off.
- The default group of Bark channels is `Bursar`.

### Security

- Notification and browser-push requests only reach public addresses: every IP is checked again when connecting, so a DNS change after validation cannot point them inward, redirects are checked, and environment proxies are not used. `GPUOPS_ALLOW_PRIVATE_WEBHOOK_URL=1` lifts this for super administrators' own channels only.

### Upgrade notes

- Migrations `0096`–`0100` run automatically at startup. If `usage_records` holds millions of rows, build `idx_usage_username_timestamp` with `CREATE INDEX CONCURRENTLY` first, so that `0100` has nothing left to build; see [Operations](docs/operations.md#upgrades).
- SSH key sync needs this version of the node agent. Syncing to a node with an older agent fails, and the user's page says so; sync again after upgrading it.
- Migrations `0101`–`0103` also run at startup. SSH login notices appear once node agents are upgraded.
- Migration `0104` adds `holiday_campaigns` and runs at startup. The dynamic SSH banner is disabled by default; upgrade node agents to render it and to merge it with personal notices.
- Before relying on channels or browser push, check that their domains resolve to public addresses on the controller (a proxy's fake IPs in `198.18.0.0/15` are refused), and set a real `web_push_vapid_subject`; see the [administrator guide](docs/admin-guide.md#notifications).

## [0.1.1] - 2026-12-14

### Fixed

- **Account status with exclusive points** — account-level `status` (`users.status` and balance/user endpoints) now evaluates total usable balance (`general + carryover + topup + exclusive_balance`) so users with positive node-exclusive points are no longer shown as `blocked` or `warning` while per-node CPU/GPU/memory enforcement remains strictly isolated per node. When general pools are in overdraft but exclusive points keep the account active, the UI displays an "Exclusive nodes only" indicator.
- **Desktop Liquid Glass scroll flicker** — fixed compositor flickering during scrolling by placing the fixed ambient mesh at `z-index: 0` below `#app`, keeping real `backdrop-filter` pinned on floating overlays (sticky header, dialogs, drawers, poppers, toasts) without overlapping per-card `backdrop-filter` passes, and pausing pointer specular updates while scrolling.

## [0.1.0] - 2026-12-14

### Added

- **Rack power dashboard** (`/admin/racks`) — racks, slot assignments, allocated power budgets, live GPU power draw, and flags for unreported or under-budgeted nodes. Racks start empty.
- **Low-balance email alerts** — a points warning threshold in Mail settings; one email per downward crossing, queued transactionally and retried.
- **GPU visibility "none"** — a node-user GPU policy can now hide every GPU instead of only restricting to a subset (`deny_all`).
- **Durable node account actions** — account creation and UID/GID alignment are persisted, leased, retried, and completed only by a node receipt (`POST /api/node/actions/:id/result`).
- **Node recommendation panel** in account provisioning, and a structured new-account request form (research direction, workload, usage intensity).
- **`scripts/finish_pending_release.sh`** — backup, primary install, commit and migration verification, and primary-to-standby sync in one pass. The HA sync worker now also synchronises and verifies migration files.
- **English interface** — a 中 / EN switch in the header and on the sign-in page. Every string is translated through a reviewed dictionary (`web/src/lib/zhToEn.dict.ts`); `web/scripts/check-ui-translations.mjs`, also run in CI, fails when a string has no English entry.
- **Mobile layout** — phones and narrow windows get a bottom tab bar per role, a menu drawer, and paginated card lists instead of wide tables.
- **Top-up points** — a non-expiring pool for manual credits that the monthly reset leaves alone. A credit first repays debt in the general balance, and top-up is spent last (node-exclusive → carryover → general → top-up). The points routes accept `"scope": "topup"`, and balance responses and the user CSV backup carry `topup_balance`.
- **Free nodes** — nodes with points enforcement off are reported as `billing_enabled=false`, and **Node accounts** shows their prices as free.
- **Process audit drill-down** — one sortable row per platform user and local account for the chosen range, expanding to that account's samples and kill records. Process-sample retention keeps exactly the trailing N×24 hours and previews what a new window would delete.
- **Telemetry retention** — `node_runtime_snapshots` and `metric_reports` are pruned daily in small batches (`telemetry_retention_days`, `telemetry_prune_time`, `telemetry_prune_batch_size`), and `/api/metrics` rejects reports older than `metrics_max_report_age_hours` with `422`.
- **Graduation-due CSV** — `GET /api/admin/users/graduation-due/export.csv` lists the platform UID, node UIDs and GIDs, and shared directories of users whose expected graduation month has been reached.
- **Ignore a registration** — `POST /api/admin/registration-requests/:id/ignore` sets a request aside without mail and frees its username, email, and student ID.
- **SSH guard without disconnects** — `POST /api/admin/nodes/:id/ssh-guard` accepts `"kick_ssh_all": false` to turn the guard on while current sessions stay.
- **Release artifacts** — `scripts/build_release_artifacts.sh` builds the controller, agent, and Web UI once from `git archive`; `scripts/deploy_controller_artifact.sh` and `scripts/deploy_node_agent_artifact.sh` deploy them with checksums, backups, canaries, automatic rollback, and `--rollback`.
- **Agent installer modes** — `AGENT_BINARY_ONLY=1`, `ROLLBACK_AGENT_BACKUP`, and `TIME_SYNC_ONLY=1` in `install_agent_local.sh`, plus `scripts/configure_time_sync_local.sh` for step-free time sync with chrony, timesyncd, or ntpd. `node-agent -version` prints the version label.
- **Controller metrics** for replays, 4xx and 5xx report failures, too-old reports, dropped system-account processes, and agent authentication failures by cause.
- **CI** runs the PostgreSQL integration tests (`GPUOPS_TEST_DATABASE_URL`) and the UI translation check.

### Changed

- The operations dashboard is reorganised around user activity, process time, balances, and daily trends, scoped to the nodes the viewer may see.
- Cluster status, node management, and the interface demo are localised.
- Workspace distribution to compute nodes no longer copies `docs/`, and the previous node deployment report is archived instead of overwritten.
- Controller builds embed the commit, build time, and dirty-tree flag.
- The desktop Web UI uses frosted-glass surfaces, moves explanations into ⓘ popovers, and scrolls as one page: tables no longer have fixed heights and page on the client (30 rows on desktop, 15 on mobile). The first-run Setup page follows the same pattern.
- Balances and recharge amounts are stored as `NUMERIC(14,4)`, and every ledger write rounds to four decimals, so per-minute charges are no longer rounded away.
- Status, warnings, throttling, GPU access, memory limits, and low-balance emails use the usable balance (general + carryover + top-up); a node's exclusive points count only on that node.
- An overdraft kill is queued per node, only where that node's usable balance crosses the limit, and never on a node whose points enforcement is off.
- The automatic usage prune deletes raw `usage_records` only and keeps daily usage summaries forever. A manual range delete subtracts exactly the deleted rows from the summaries, and a username rename merges them.
- Agent `401` responses are unchanged, but the controller logs their cause (missing token, unknown token, token not valid for the node) once per source every ten minutes.
- The SSH lists page suggests the selected node's own OS accounts, mapped or not.
- `scripts/finish_pending_release.sh` checks that every migration has been applied, not only the newest, and accepts `POSTGRES_USER` and `POSTGRES_DATABASE`.
- Controller startup no longer runs sudo for shared workspace directories that already have the right owner and mode, and looks up each account's platform UID once per compensation pass.

### Fixed

- Disk capacity alerts are latched per mount point, so repeated reports and restarts no longer duplicate critical events, and they no longer inflate suspected-user summaries.
- Date-only `to` filters include the whole day at PostgreSQL microsecond precision.
- Queued node actions use the same normalised payload as immediately delivered ones.
- An empty GPU allow-list was treated as "no restriction" at several layers; a corrupted agent policy state file now keeps existing restrictions instead of lifting them.
- Leftover deployment-specific branding was removed from the interface demo.
- An HA standby no longer re-sends balance alert emails copied from the primary's database.
- `/api/metrics` returned `500` when an older agent cut a command line inside a multi-byte character, and the agent then replayed the report every minute. Command lines are now sanitised without splitting characters, and data errors answer `422`.
- GPU time was charged for one minute per report even when the report covered more; it now uses the report interval, as CPU time already did.
- The agent replays its backlog in bounded rounds (30 reports, 15 seconds, 10 attempts per report) and moves reports the controller rejects to `pending.dead.jsonl`, so one bad report can no longer replay forever.
- System accounts (UID below 1000, and `nobody`) are never reported, billed, or killed by the agent; the controller drops well-known daemon accounts from older agents' reports.
- A balance alert for a user without an email address or platform account is marked skipped instead of retrying forever, and delivery stops after 12 attempts.

### Security

- Node security event details and suspicious-account summaries are HTML-escaped before rendering. Process command lines captured by mining detection could previously inject markup into an administrator's session.
- A deny-all GPU visibility policy also carries a sentinel GPU index, so agents that predate `deny_all` hide every GPU instead of removing the restriction.
- GPU policy state files are written atomically with mode `0640`, so an interrupted write can no longer leave a state file that blocks every later policy update.
- Statistics routes reject date ranges longer than 1,830 days.
- Node-scoped dashboard totals no longer include node-exclusive points or grants from nodes the viewer cannot see.
- Operator scripts pass the admin token to `curl` on standard input instead of in process arguments.
- Node action delivery tokens are compared in constant time.
- `scripts/deploy_installed_nodes_only.sh` passes the agent token over the SSH session's standard input (`AGENT_TOKEN_STDIN=1`) instead of as a `sudo` argument, and extracts per-node private keys into a private temporary directory removed on exit.
- `scripts/deploy_controller_artifact.sh` refuses to restart the controller while an HA sync is running.

### Upgrade notes

- Migrations `0081`–`0089` run automatically at startup. `0088` rewrites `users.balance` and `recharge_records.amount` as `NUMERIC(14,4)`, which locks those tables while it runs. On a large `metric_reports` table, build `idx_metric_reports_timestamp` with `CREATE INDEX CONCURRENTLY` before upgrading so that `0089` has nothing left to build.
- `metrics_max_report_age_hours` must be at least one day shorter than `telemetry_retention_days`, and `telemetry_prune_time` must fall outside 02:00–03:59; the defaults (168 hours, 30 days, 04:30) satisfy both.
- Roll out node agents before the controller. An older agent does not acknowledge durable account actions, so those actions fail once they reach their retry limit.

## [3.2.0] — 2026-08-14

First public release. The version number continues the internal series this project was developed under; there are no earlier public releases.

### Included

- **Controller** — HTTP API, policy engine, usage accounting, ordered forward-only migrations applied at startup, scheduled jobs, and same-origin hosting of the Web UI.
- **Node agent** — metric collection, action execution, CPU and memory limits, SSH state reporting, and security signals.
- **Web UI** — Vue 3 and Element Plus, built to `web/dist` and served by the controller.
- **Two deployment paths** — a source build supervised by systemd, and a container image with a `docker compose` profile that runs PostgreSQL and the controller together.
- **First-run Setup** — a wizard for platform identity, registration domains, SSH entry, pricing, user guidelines, SMTP, and HA. It refuses to save while a required readiness check fails.
- **Bilingual documentation** — English is the source language and `docs/zh-CN/` is a complete mirror, enforced by `scripts/check_docs.sh` in CI.

### Defaults worth knowing

- The Web and API listener defaults to `8080`; the internal agent and HA listener defaults to `8081`.
- `dry_run` should stay `true` for the first days of a rollout. Usage is recorded and cost is calculated, but nothing is deducted.
- The balance, usage, and `/metrics` endpoints all require a credential. None of them is anonymous.
- Session cookies are `HttpOnly` and `SameSite=Lax`, and every non-GET session request must carry `X-CSRF-Token`.
- All credential comparisons are constant-time.

### Known limitations

- HA is operational automation, not a consensus protocol: no quorum, no automatic leader election, and no split-brain protection. Preventing two simultaneously active primaries is the operator's responsibility.
- The platform is not a multi-tenant isolation boundary. A user who can escalate to root on a compute node can defeat node-local enforcement.
- Migrations are forward-only. Rolling back means restoring a backup.

### Upgrading from an internal deployment

- Ports moved to `8080` and `8081` from `60039` and `60040`. Set `listen_addr` and `internal_listen_addr` explicitly to keep the old values, and update firewall rules, `CONTROLLER_URL` on every node, and reverse proxies before upgrading.
- Node-side helpers now send an operator credential, read from `GPUOPS_QUERY_TOKEN` or `/etc/gpu-ops/query-token`, because the balance endpoint is no longer anonymous.
- `docker-compose.yml` no longer carries a database password. Supply `POSTGRES_PASSWORD` in `.env`.

[3.2.0]: https://github.com/atoz03/Bursar/releases/tag/v3.2.0
