# Administrator Guide

**English** | [简体中文](zh-CN/admin-guide.md)

Modules, permissions, and security rules for administrators and delegated operators.

## Roles

### Administrator (`admin`)

Full access to every module: node policy, points, registration review, account mapping, security response, mail configuration, and HA.

### Power user (`power_user`)

Access only to the capabilities granted by permission bits:

| Permission | Grants |
| --- | --- |
| `view_board` | Operations dashboard |
| `view_nodes` | Node status |
| `manage_nodes` | Node policy changes and remote actions |
| `review_requests` | Registration and profile review |
| `manage_points` | Points administration |
| `manage_platform_users` | Platform user administration |

Points administration is subdivided further — user lists, filtered batches, all-user batches, records, monthly configuration, and special rules each have their own bit — so a delegated operator can be given exactly one of them.

Requests authenticated with `admin_token` bypass all of these checks. See [Security model](security.md).

## Interface

The console follows the browser: phones and narrow windows get a mobile layout with a bottom tab bar (for administrators: points, review, cluster, nodes, and more), card lists instead of wide tables, and a menu drawer. Explanations sit behind ⓘ popovers next to the field or title they describe. The page is the only scroller; long tables page at 30 rows on desktop and 15 on mobile. The 中 / EN button switches the interface between Chinese and English.

## Module map

### Overview

| Page | Path |
| --- | --- |
| Operations dashboard | `/admin/board` |
| Cluster overview | `/admin/status` |
| Cluster health, storage, and idle GPUs | `/admin/status?tab=doctor`, `?tab=storage`, `?tab=idle` |
| Audit trail | `/admin/status?tab=audit` |
| Rack power | `/admin/racks` |

### Resources and billing

| Page | Path |
| --- | --- |
| Node management | `/admin/nodes` |
| Process audit | `/admin/usage` |
| Capacity trend | `/admin/usage?tab=capacity` |
| Points management | `/admin/points` |
| Monthly billing | `/admin/points?tab=billing` |

### Accounts and access

| Page | Path |
| --- | --- |
| Platform users | `/admin/users` |
| Account mapping | `/admin/accounts` |
| Account provisioning | `/admin/account-provision` |
| Registration and profile review | `/admin/requests` |
| Power users | `/admin/power-users` |
| SSH lists (allow / deny / exempt) | `/admin/whitelist` |
| SSH guard dry run | `/admin/whitelist?mode=preview` |

### System and continuity

| Page | Path |
| --- | --- |
| HA synchronisation | `/admin/ha` |
| Announcements | `/admin/announcements` |
| User guidelines | `/admin/guideline` |
| Administrator notebook | `/admin/notebook` |
| Mail settings | `/admin/mail` |
| Notifications | `/admin/notifications` |
| First-run Setup | `/admin/setup` |

## Node management

Per-node policy switches:

- **SSH guard** — block accounts that are not registered on the platform. Turning it on disconnects the node's current SSH sessions; through the API it can be turned on without disconnecting them (`kick_ssh_all: false`), and new logins are checked immediately either way.
- **Points enforcement** — whether usage is charged and limits are applied on this node.
- **Pricing** — GPU price and CPU core-minute price, set per node.
- **Exclusive users** — reserve a node for specific users.
- **Visibility** — restrict which power users can see the node.
- **GPU visibility** — per user, choose all GPUs, only selected GPUs, or none. The restriction is enforced through device ACLs when a process opens a GPU, so it applies to processes started afterwards and does not interrupt running jobs.

Remote actions: sync now, disconnect SSH sessions, and terminate a user's processes. These act on the node immediately. Validate with `dry_run: true` before relying on them.

The node list flags risk with an emoji next to the node ID, and a banner summarises nodes with security events in the last 7 days.

Disk capacity alerts are latched per node and mount point. A mount raises one critical event when it crosses the threshold, and re-arms only after it has stayed below the threshold for 30 minutes, so repeated reports and controller restarts do not duplicate the event. Disk capacity events are not counted in the suspected-user summaries or node risk counts.

## Rack power

The rack power page records racks (capacity in watts and slot count) and places nodes into slots with an allocated power budget. Racks start empty; administrators maintain them on the page. For each rack it shows allocated power against capacity, live GPU power draw and GPU power limits reported by the agents, and an estimate of whole-node power. It flags nodes that are placed but not reporting, and nodes whose allocated budget is below the sum of their GPU power limits, with a suggested budget of the GPU limits plus a 500 W host reserve.

## Cluster health

Cluster overview has three more tabs for super administrators. They list facts and draw no conclusions.

- **Health** shows one row per node: report age, agent, kernel, and NVIDIA driver versions, GPUs reported against GPUs expected, uncorrectable ECC errors, maximum temperature, GPUs whose PCIe link runs narrower than its maximum, the Xid count, time sync source and offset, NFS mounts and their latency, D-state processes, the report backlog, and root and fullest mount usage. The expected GPU count is the most GPUs the node has reported, or the value pinned in `gpu_expected_counts`; after a GPU is removed for good, **Use current** sets it to the GPUs reported now. A lower PCIe link generation on an idle GPU is normal power saving and is not counted.
- **Storage** lists every local mount on every node, fullest first, and per-user disk usage: home directory size and quota usage, merged under the bound platform account. The two columns are measured differently and are not added together.
- **Idle GPUs** lists processes that hold at least `gpu_idle_min_memory_mb` of memory on a GPU whose utilisation stays at or below `gpu_idle_max_util_percent`. After `gpu_idle_minutes` the bound platform user is reminded (`user.gpu.idle_reminder`, once per process every 12 hours); after twice that, administrators are notified (`gpu.idle.escalated`, once every 24 hours). The timer resets as soon as the GPU gets busy, the memory is released, or the process exits. The platform never ends these processes.

The same reports drive two alerts. `gpu.hardware.alert` fires when a node reports fewer GPUs than expected, an uncorrectable ECC error, or a GPU at or above `gpu_alert_temperature_c` for `gpu_alert_consecutive_reports` reports in a row; ECC and temperature alerts name the processes on the affected GPU. `disk.usage.alert` fires when a local mount reaches `disk_usage_warn_percent` or `disk_usage_critical_percent`, once per level, mount point, and day. Subscribe to them on the notifications page (`/admin/notifications`); [Configuration](configuration.md#cluster-health-and-budget-alerts) lists the thresholds. An HA standby sends none of them.

## Audit trail

Cluster overview → **Audit** (super administrators) records every change an administrator or power user makes in the console or through the API — Setup, points and recharges, SSH lists and the SSH guard, node actions and limits, account mapping and provisioning, notification channels, HA, platform users and roles — and the CSV exports of users, usage, the capacity trend, monthly billing, and the audit trail itself. Successful, failed, and permission-denied requests are all recorded with the operator and role, action, target, result, summary, and client IP; the detail view shows the request and result and, for some actions, the state before the change.

Passwords, tokens, private keys, and extraction codes are replaced with `[redacted]` before they are stored, and webhook addresses keep only their host. Recording is best-effort: a failed audit write never fails the operation. The list shows the newest 500 matching entries, and a CSV export holds up to 20,000.

## Process audit

The process audit page shows one row per platform user and local account for the applied time range: nodes, sample and process counts, peak CPU and memory, cost, and kills, all sortable. Expanding a row loads that account's samples and kill records for the same range, so the detail always matches the row. The page lists facts; it does not label anyone as risky.

Process-sample retention lives in the page's data tools. A setting of N days keeps exactly the trailing N×24 hours and advances continuously; before you save, the drawer shows how many samples exist, how far back they reach, and how many the new window would delete. Daily usage summaries are kept when raw samples are pruned.

**Capacity trend** (Process audit → **Capacity Trend**, super administrators) shows GPU utilisation over the last 7 or 30 days: GPU-hours used against capacity, active users, and points used, by day, by GPU model, and by node. The CSV export has one row per node.

- GPU-hours used is the time a GPU has a compute process on it, counted once however many processes share the GPU. The monthly bill's GPU process hours add up per process, so the two figures are not meant to match.
- Capacity is each node's current GPU count × 24 hours × days. Only completed days in Beijing time are counted, never today. After GPUs are removed from a node, its past utilisation can exceed 100%.
- The controller aggregates the data in the background, starting about two minutes after startup and then checking every hour. After an upgrade it fills in up to 90 days of history, as far back as the raw process samples reach. The daily results are kept.

## Points management

- Adjust an individual user's general, carryover, top-up, or node-exclusive points.
- Apply a batch change across all users, or across a filtered set.
- Configure the monthly reset by degree category, with per-user special rules.
- Configure the carryover ceiling. This is a cap on the accumulated carryover pool, not a cap on how much may be added each month.
- Configure the monthly maximum overdraft. Exceeding it queues termination of the user's processes on each node where the usable balance, including that node's exclusive points, crosses the limit, never on a node whose points enforcement is off.

**Top-up points** are the default target of manual credits in the adjust dialog and both batch forms. They never expire and the monthly reset leaves them alone; a credit first repays any debt in the general balance (recorded as a debt repayment). `POST /api/users/:username/recharge` credits top-up for positive amounts.

Deduction order is **node-exclusive → carryover → general → top-up**; only what none of them covers becomes debt in the general balance. Node-exclusive points do not participate in monthly carryover and do not expire monthly. Balances are stored with four decimal places.

The monthly reset sets general points to the month's grant, caps carryover at the ceiling, and keeps top-up points. Until a monthly configuration is saved, grants are 200 (doctoral), 100 (master's), and 50 (other), with a carryover ceiling of 500.

Every points operation is recorded with timestamp, operation, target, delta, and points type.

**Monthly billing** (Points management → **Monthly Bill**, super administrators) lists, for a calendar month in Beijing time, each account's GPU process hours, points used, monthly grant and the share of it used, extra points granted, current balance, node-exclusive balance, and most-used node type, and exports them as CSV. Usage comes from the daily usage summaries, which are kept forever; extra points are the month's positive points records other than the monthly reset and carryover; the monthly grant follows the current configuration. When a regular user's points used reach `budget_alert_ratio` (default 0.8) of the monthly grant, the user gets one `user.points.budget_alert` reminder that month in their inbox and on their channels; no channel is required.

**Low-balance email.** Mail settings holds a points warning threshold; until one is saved, the controller's `warning_threshold` applies, and `0` disables the alert. When a user's available points (general plus carryover plus top-up, excluding node-exclusive points) cross from above the threshold to at or below it — through billing or a manual adjustment — one email is queued and delivered by the scheduler with retries, to the user's [notification email](#notifications) if one is bound and to their registration email otherwise. The alert re-arms once the balance rises above the threshold again. An alert for a user with no email address or no platform account is marked skipped instead of retried, and so is one that still fails after 12 attempts. A controller configured as an HA standby does not send these emails.

## Accounts and access

**Platform users.** Status, block and unblock, delete and restore, duplicate-identity detection. The graduation-due list can be exported as CSV (**Export UID**): one row per node account (or one row without node columns) for each user whose expected graduation month has been reached, with the months overdue, the platform UID, the node UID and primary GID, and the shared workspace directories.

**Registration review.** Besides approving or returning a registration, a reviewer can ignore it, for example spam: no account is created, no email is sent, and the username, email, and student ID are released for a new request. The reviewer and an optional note are recorded.

**Account mapping.** Maintains `(node_id, local_username) → platform user`. The rebinding monitor flags a local account that rebinds frequently within a time window or that has been associated with several platform accounts. Flagged accounts carry a red dot and can be blocked directly from the risk panel.

Mapping identity is matched exactly on node ID plus node account. Editing a mapping from `alice` to `alice2` points it at a different node identity; it does not rename the Linux account. Adding or editing a mapping only accepts a target account that already exists in the node's latest snapshot; use account provisioning when the account does not exist yet. If an old account still holds the user's platform-wide UID, direct mapping or provisioning is refused until the old account is migrated or removed on the node.

**Account provisioning.** Provisions a node account and delivers credentials as ciphertext in the platform plus an extraction code by email. If the account is already mapped to the same platform user, a second confirmation allows regenerating and resending.

Account creation and UID/GID alignment actions are persisted, retried under a lease, and complete only when the node acknowledges them. Failure reasons are shown in the not-ready account details.

**SSH public keys.** Users maintain their own keys under **Node accounts → SSH Public Keys** and sync them to the node accounts bound to them. The platform manages only the lines between the `GPU-OPS MANAGED KEYS` markers in `authorized_keys`; the key written at provisioning and keys users add themselves are left alone. Regenerating a key in account provisioning rewrites the whole file, which removes the managed keys until the user syncs again. Unbinding, force-unbinding, or deleting an account does not remove keys already written to a node; to refuse further logins right away, add the account to the SSH deny list. The controller log records each addition, deletion, and sync with the username and source IP, and additions and deletions with the key fingerprint.

While provisioning, a recommendation panel ranks online nodes by current SSH and GPU load, free disk, accounts already assigned, users with the same advisor, and similarity between the applicant's request and those of existing users on the node. It is advisory; the administrator still chooses the node. To keep specific nodes out of the ranking, list their IDs in `PROVISION_BLOCKED_NODE_IDS` in `web/src/views/pages/AdminAccountProvision.vue`.

**SSH lists.** Allow, deny, and exemption lists in one place, with a reason and source recorded per entry. When adding an entry, the account suggestions come from the selected node's own OS accounts.

**SSH guard dry run** (SSH lists → **Dry Run**, super administrators, read-only) shows what enforcing the SSH guard would do on every node: the accounts that would be disconnected now, and the accounts active in the last N days that would be refused at their next login, each with the reason — not in the allow list, in the deny list, or not an exclusive user of an exclusive node. The node table adds the allow, deny, and exempt list sizes, the agent `401`s of the past hour, and the node's last successful policy download, both kept in controller memory and reset on restart, so you can tell whether a node actually receives its policy. Check it before turning the guard on or changing the lists.

## Announcements

Announcements (`/admin/announcements`, super administrators) are listed on users' notice page and in the notice drawer, pinned ones first.

- **Pin** keeps an announcement above the others; unpinning returns it to where it was.
- **Move up / down** reorders announcements within the pinned or the unpinned group. Within a group, a higher sort value comes first, then the newer announcement; moving renumbers the sort values.
- **Edit** changes the title, text, pin, and sort value; the attachment stays. Editing, pinning, and reordering notify nobody — only publishing sends `user.announcement.published`.

## Mail

Mail settings holds the primary SMTP server and an optional backup server. A server on port 465 is contacted over implicit TLS; other ports upgrade with STARTTLS when the server offers it.

- With the backup enabled, a mail the primary cannot send — incomplete settings, a failed connection, or a refused message — goes through the backup. **Notifications first** reverses the order for notification mail only: email fallback, and the verification codes, test mails, and balance alerts sent to a user's notification email.
- The switch happens after at most 15 seconds when a server cannot be reached and 60 seconds when it stops answering. The controller log records why, never the password.
- **Send test** uses only the server you choose and never switches, so a backup can be tested before it is enabled.
- The binding page and the verification and test mails ask users to add the sender address to their allow-list: the address of the server that notification mail tries first. If you change it, users need to allow the new one, and mail sent after a failover comes from the other server's address.

## Notifications

The notifications page (`/admin/notifications`) configures global channels for administrator events and each administrator's or power user's personal channels. Channel types are WeCom, Feishu, and DingTalk group robots, PushPlus, ServerChan, Telegram, Bark, ntfy, and generic webhooks. Every robot message carries `Bursar` in its footer, so a robot restricted by keyword can use that.

**Inbox and email fallback.** Every notification to a user (`user.*` events, except announcements) is written to the user's inbox, with or without channels. When no real-time channel — an enabled personal channel or a browser with notifications on — can deliver it, or every real-time delivery fails, it is emailed if its priority reaches the user's setting. After a user binds a notification email for the first time the default is **normal** and above, which covers every personal reminder; without one, mail goes to the registration email and only **high** and above is sent. Users can change or disable this. Messages for one account are merged into one email (up to 20), at most 10 emails per 24 hours, and a message read before it is sent is skipped. Users whose real name is in Latin letters without Chinese characters get the common notifications, fallback email, and SSH login notices in English.

**Notification email.** Users bind their own address, of any domain, by entering the 6-digit code sent to it. The registration email does not change and is still used for password reset and account delivery.

**Outbound addresses.** Channel and browser-push requests leave the controller, so they may only reach public addresses: private, loopback, link-local, Tailscale (`100.64.0.0/10`), and reserved ranges are refused, as are `localhost`, `*.local`, `*.internal`, and `*.ts.net`. Robot webhooks must use the platform's own domain over HTTPS (`qyapi.weixin.qq.com`, `open.feishu.cn` or `open.larksuite.com`, `oapi.dingtalk.com`). Every connection resolves the name again, checks each IP, and connects only to a checked IP, without using `HTTPS_PROXY`.

- If the controller's DNS returns a proxy's fake IP (`198.18.0.0/15`), all of these requests are refused. Check before deploying that the channel and push domains resolve to public addresses on the controller.
- To let super administrators reach an internal service, set `GPUOPS_ALLOW_PRIVATE_WEBHOOK_URL=1` on the controller. It applies only to super administrators' webhook, Bark, ntfy, and Telegram channels.

### Browser notifications

Users turn on Web Push per browser; browsers require the console to be served over HTTPS. The controller sends to the browser vendor's push service — `fcm.googleapis.com` (Chrome), `*.notify.windows.com` (Edge), `updates.push.services.mozilla.com` (Firefox), `web.push.apple.com` (Safari). A browser whose service the controller cannot reach gets nothing, and email fallback applies. The VAPID keys are generated on first use and stored in the database; replacing them invalidates every subscription.

Push services receive a contact address, `mailto:admin@example.com` by default. Set a real one before use:

```sql
INSERT INTO app_settings(key, value, updated_at) VALUES ('web_push_vapid_subject', 'mailto:ops@your-domain.example', NOW())
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW();
```

### SSH login notices

At SSH login, a node shows the user's unread inbox messages in a colored banner, most urgent first, five at most. The node agent refreshes it every 60 seconds, so it disappears within about a minute of the messages being marked read. Login only reads a local file and never waits for the controller; an agent that cannot reach the controller for an hour removes the banners. Only the account owner can read its banner. Super administrators have no inbox and see none.

- Set [`public_base_url`](configuration.md#notifications) on the controller (on each controller of an HA pair) to add a link to the console.
- The agent installs `/etc/profile.d/99-gpuops-notices.sh` and, because zsh does not read that directory, a managed block at the end of `/etc/zsh/zprofile`. fish and csh are not supported. `scp`, `rsync`, and `ssh node command` show nothing.
- To turn it off or tune it on a node, see [Node agent](node-agent.md#ssh-login-notices).

## Security events

### Suspected malicious users

This is not a manual label. The controller aggregates `node_security_events` over a 7-day window, grouped by `node_id + username`:

| Field | Meaning |
| --- | --- |
| `hit_count` | Number of triggers in the window |
| `last_seen_at` | Most recent trigger |
| `reason_hints` | Aggregated reasons |
| `phenomena` | Suspected behaviour, such as mining or SSH brute force |
| `mining_suspected` | Whether a `suspected_mining` event was hit in the window |

Only events that carry a username reach this list. Port-scan events usually have no associated user and appear only in the security audit log.

Default limits: 200 rows on node detail, 500 on the security events page.

### Detection rules

Values below are the constants in `controller/api.go`. Verify them again if you change detection logic.

| Event | Condition | Severity | Cooldown |
| --- | --- | --- | --- |
| `suspected_mining` | Process command line matches mining keywords (`xmrig`, `cpuminer`, `minerd`, `ethminer`, `lolminer`, `nbminer`, `stratum`, `randomx`, `ethash`, …) | `critical` | 2 min |
| `high_cpu_load` | Node CPU load ≥ 95% of total capacity | `warning` | 5 min |
| `ssh_failed_login_spike` | More than 20 failed SSH logins in 5 minutes | `critical` | 30 min |
| `ssh_bruteforce` | Agent brute-force signal active | `critical` | 30 min |
| `abnormal_port_scan` | Agent port-scan signal active | `critical` | 30 min |
| `disk_full_risk` | `/`, `/home`, or `/mnt` at ≥ 98% used or ≤ 1 GB free | `critical` | 10 min |

A `high_cpu_load` event names only the users carrying the load — those using at least one core and either 10% of the node or 15% of the current load, or, when the load is spread thin, the heaviest users covering half of it — and stores their top processes, so idle shells on a busy node are not listed.

Cooldown suppresses repeat writes of the same event type on the same node, so a persistent condition does not flood the log. Agent-signal events additionally hold for 10 minutes before being treated as cleared.

## Response playbooks

### Suspected mining

1. Open node detail and review the suspected-user list and the security audit log.
2. Check the command samples and trigger reasons.
3. Block the account, disconnect SSH, and terminate its processes.
4. Review the account's mapping history and recent points consumption.
5. Notify the user and freeze related accounts if warranted.

### SSH attack spike

1. Review `ssh_failed_login_spike` and `ssh_bruteforce` events.
2. Add suspect accounts to the deny list.
3. Confirm the SSH guard is enabled on that node.
4. Re-check the allow and exemption lists so an exemption is not acting as a back door.

### Disk nearly full

1. Open the `disk_full_risk` event for the affected mount and free space.
2. Identify heavy `/home` consumers on node detail.
3. Ask the user to clean up, or clean up on their behalf; restrict the account temporarily if needed.

## Keeping this document accurate

Update this guide whenever modules, permissions, security rules, thresholds, or response actions change. The code paths that trigger an update:

- `web/src/views/pages/Admin*.vue` — module behaviour
- `web/src/router/index.ts`, `web/src/views/Layout.vue` — menu and permission entry points
- `controller/api.go`, `controller/database.go` — security rules, thresholds, event logic
- `config/controller.yaml` — meaning of policy parameters

Before each release, confirm menu paths match, the threshold table matches the code, the suspected-user definition matches the query, and any new module is listed here — in both languages.

## Related

- [User guide](user-guide.md)
- [API reference](api-reference.md)
- [Operations](operations.md)
- [Security model](security.md)
