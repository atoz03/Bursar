# Node Agent

**English** | [简体中文](zh-CN/node-agent.md)

The node agent runs on every Linux compute node. It reports hardware, process, GPU, disk, SSH, and service state to the controller, and applies the policy actions the controller returns.

## Why the agent is not containerised

The agent needs write access to cgroup v2, systemd units, the host process table, `/etc/passwd`, SSH configuration, and the NVIDIA driver stack. Running it in a container would require so much host access that the isolation would be meaningless. Install it directly on the host with systemd. Only the controller ships as a container image.

## Prerequisites

Run the read-only prerequisite check first. It inspects the node and changes nothing:

```bash
bash scripts/node_prereq_check.sh
```

The node needs:

- Linux with systemd (recommended) or cgroup v2 at `/sys/fs/cgroup`;
- network reachability to the controller's internal listener;
- `nvidia-smi` on GPU nodes;
- root privileges for the agent service.

## Installation

From a checked-out repository on the node:

```bash
sudo env \
  NODE_ID=node-01 \
  CONTROLLER_URL=https://controller.example.org:8081 \
  AGENT_TOKEN='<node-or-global-agent-token>' \
  bash scripts/install_agent_local.sh
```

The installer builds the binary, writes `/etc/gpu-cluster/node-agent.env`, installs the `gpu-node-agent` systemd unit, and optionally installs the SSH guard and host-security hooks.

To keep the token out of `sudo`'s arguments and `auth.log`, set `AGENT_TOKEN_STDIN=1` and send the token as the first line of standard input, or point `AGENT_TOKEN_FILE` at a file that holds it.

The installer also has single-purpose modes. They need no token and leave the environment file, the unit, sshd, PAM, and the firewall alone:

| Variable | Effect |
| --- | --- |
| `AGENT_BINARY_ONLY=1` | Install the prebuilt binary named by `PREBUILT_AGENT_BIN` with checksum `PREBUILT_AGENT_SHA256`: verify it, back up the current one under `/var/backups/gpu-node-agent`, swap atomically, restart only `gpu-node-agent`, and roll back if the new binary does not stay up |
| `ROLLBACK_AGENT_BACKUP=<path>` or `latest` | Put a backup from `/var/backups/gpu-node-agent` back and restart the service |
| `TIME_SYNC_ONLY=1` | Check or configure time sync; see [Time sync](#time-sync) |

`scripts/deploy_node_agent_artifact.sh` drives these modes across the fleet from a release artifact; see [Operations](operations.md#node-agents). `node-agent -version` prints the binary's version label without reading any configuration.

`NODE_ID` is a stable operator-chosen identifier. It is not required to be an IP address or an SSH port. Once a node reports under an identifier, keep it: usage history, account mappings, and per-node points are keyed to it.

## Environment variables

Set these in `/etc/gpu-cluster/node-agent.env`.

### Required

| Variable | Meaning |
| --- | --- |
| `NODE_ID` | Stable node identifier |
| `CONTROLLER_URL` | Base URL of the controller listener the agent reports to |
| `AGENT_TOKEN` | Global agent token, or this node's token from `agent_node_tokens` |

### Timing and sampling

| Variable | Default | Meaning |
| --- | --- | --- |
| `INTERVAL_SECONDS` | `60` | Reporting interval; the controller uses it to convert samples to cost |
| `ACTION_POLL_INTERVAL_SECONDS` | `1` (installer sets `2`) | Action poll interval |
| `CPU_MIN_PERCENT` | `1.0` | Ignore processes below this CPU percentage |
| `STATE_DIR` | installer-managed | Local state directory |

### Collection caches

| Variable | Default | Meaning |
| --- | --- | --- |
| `LOCAL_USERS_REFRESH_SECONDS` | `900` | Local account list refresh interval |
| `LOCAL_USERS_COLLECT_TIMEOUT_SECONDS` | `8` | Timeout for collecting local accounts |
| `SYSTEM_SERVICES_REFRESH_SECONDS` | `1800` (installer sets `60`) | Service status refresh interval |
| `SYSTEM_SERVICES_COLLECT_TIMEOUT_SECONDS` | `8` | Timeout for collecting service status |
| `SYSTEM_SERVICES_CHECK_UNITS` | built-in list | Comma-separated systemd units to monitor |
| `DISK_QUOTA_REFRESH_SECONDS` | `120` | Disk quota refresh interval |
| `GPU_BUS_MAP_CACHE_SECONDS` | `600` | GPU bus-ID map cache lifetime |
| `GPU_INVENTORY_CACHE_SECONDS` | `1800` | GPU inventory cache lifetime |
| `GPU_COMMAND_TIMEOUT_SECONDS` | `4` | Timeout for `nvidia-smi` calls |
| `HEALTH_REFRESH_SECONDS` | `60` | Refresh interval of the health snapshot and the GPU ECC and PCIe fields |

### Installer options

| Variable | Default | Meaning |
| --- | --- | --- |
| `ENABLE_SSH_GUARD` | `1` | Install SSH login enforcement |
| `SSH_GUARD_EXCLUDE_USERS` | `root` | Accounts the guard never blocks |
| `SSH_GUARD_FAIL_OPEN` | `0` | Allow logins when the controller is unreachable |
| `SSH_GUARD_REALTIME_LOOKUP` | `0` | Query the controller during login instead of using the cache |
| `SSH_GUARD_SYNC_INTERVAL` | `10s` | Allow/deny list sync interval |
| `SSH_GUARD_ENFORCE_INTERVAL` | `10s` | Active-session sweep interval |
| `ENABLE_HOST_SECURITY` | `1` | Install host-security signal collection |
| `ENABLE_SHARED_NFS` | `0` | Mount the shared workspace exports |
| `SKIP_CONTROLLER_HEALTHCHECK` | `0` | Skip the controller reachability check during install |

## SSH guard

With `ENABLE_SSH_GUARD=1`, the node blocks SSH logins for accounts that are not registered on the platform, using cached allow, deny, and exemption lists synchronised from the controller's registry endpoints.

`SSH_GUARD_FAIL_OPEN` decides what happens when the controller is unreachable:

- `0` (default): logins for non-excluded accounts are denied. Safer, but a controller outage can lock everyone out of the fleet.
- `1`: logins are allowed. Less safe, but an outage does not become a lockout.

Always keep a working out-of-band path to the node — console access, or an account in `SSH_GUARD_EXCLUDE_USERS` with a key you hold — before enabling the guard on a production node.

## Tokens

Start with the global `agent_token`, then migrate to per-node tokens:

1. Fill `agent_node_tokens` on the controller, keeping `agent_node_token_enforce: false`.
2. Distribute each node's token and restart the agents.
3. Confirm every node is reporting.
4. Set `agent_node_token_enforce: true` and restart the controller.

`scripts/generate_node_agent_tokens.sh` generates the token map. To rotate the global token, put the old value in `agent_legacy_tokens` during the rollout window, then clear it.

## Report backlog and dead letters

A report the controller does not accept goes to `pending.jsonl` in `STATE_DIR`. After the next live report succeeds, the agent replays up to 30 queued reports per cycle, for at most 15 seconds, flagged as replays so the controller records their usage without issuing actions. A queued report moves to `pending.dead.jsonl` when the controller rejects it outright (`400`, `413`, `415`, or `422`, for example a report older than `metrics_max_report_age_hours`), after 10 failed attempts, or when the queue grows past 500 entries (oldest first). Each move is logged once, and the dead-letter file rotates to `pending.dead.jsonl.1` at 16 MiB.

After fixing the cause, queue dead letters again with:

```bash
jq -c .report pending.dead.jsonl >> pending.jsonl
```

The controller deduplicates on `report_id`, so a report that was already recorded is not charged twice.

## System accounts

Processes of accounts with a UID below 1000, and of `nobody`, are system daemons, not platform users: the agent does not report them, so they are never billed, and it never runs process-termination actions against them or `root`. The controller also drops processes of well-known daemon accounts (`root`, `gdm`, `messagebus`, `systemd-*`, …) from reports sent by older agents, unless the node reports a regular account with that name.

## Managed SSH keys

When a user syncs their SSH public keys, the agent updates `~/.ssh/authorized_keys` of the bound local account. It rewrites only the lines between these markers, adds the block at the end if there is none, and leaves every other line as it is:

```text
# BEGIN GPU-OPS MANAGED KEYS
# END GPU-OPS MANAGED KEYS
```

The agent runs as root in a directory the user controls, so it refuses to write, and reports why, when:

- the account does not exist on the node, or is `root` or another system account;
- the home directory does not belong to the account;
- `.ssh` is a symbolic link, is not a directory, or belongs to another account;
- `authorized_keys` is a symbolic link or not a regular file, has other hard links, belongs to another account, belongs to root and is not readable by the account, or is larger than 1 MiB;
- the markers do not pair up, because managed keys could then no longer be told apart from the user's own.

New content goes to a temporary file in `.ssh`, mode `0600` and owned by the account, which then replaces `authorized_keys` in one step. Write permission for group and others is removed, since sshd ignores the file otherwise. A file that is already up to date is not touched.

## SSH login notices

Every minute the agent downloads the unread inbox messages of the accounts bound on the node and the cluster's dynamic SSH banner (`GET /api/agent/ssh-notices`) and writes one banner per account to `/run/gpuops-ssh-notices`, a root-owned directory other users cannot list; each file is readable only by its account. Control characters are stripped from message text first. A login script, installed as `/etc/profile.d/99-gpuops-notices.sh` and as a managed block in `/etc/zsh/zprofile` between `GPU-OPS SSH NOTICES` markers, prints the banner in interactive login shells only.

When the controller returns an enabled banner, the agent renders the cluster banner and its usage reminders into `_banner.ansi`, `_banner.plain`, and `_banner.skip`. Accounts with unread notices that are not on the skip list get one merged box with the cluster banner above a divider and their personal notices below; skipped accounts get only personal notices. Accounts with no unread notices still see the cluster banner.

| Variable | Default | Effect |
| --- | --- | --- |
| `SSH_NOTICES_ENABLED` | `true` | `false` removes the banners, the login script, and the zsh block |
| `SSH_NOTICES_SYNC_INTERVAL_SECONDS` | `60` | Refresh interval |
| `SSH_NOTICES_DIR` | `/run/gpuops-ssh-notices` | Banner directory |
| `SSH_NOTICES_PROFILE_SCRIPT` | `/etc/profile.d/99-gpuops-notices.sh` | Login script |
| `SSH_NOTICES_ZSH_PROFILE` | `/etc/zsh/zprofile` | zsh login file that gets the block; `off` leaves zsh alone |
| `SSH_NOTICES_LEGACY_BANNER` | empty | Optional path to an old static banner to rename to `.disabled-by-gpuops` while the dynamic banner is active and restore otherwise; empty disables legacy takeover |

The installer rewrites `/etc/gpu-cluster/node-agent.env`, so set these with `sudo systemctl edit gpu-node-agent` — add `[Service]` and, for example, `Environment=SSH_NOTICES_ENABLED=false` — and restart the service.

## Time sync

Billing windows and replay deduplication depend on node clocks. `scripts/configure_time_sync_local.sh` keeps whatever daemon the node already runs (chrony, systemd-timesyncd, or ntpd), points it at `TIME_SYNC_SERVER`, and only slews the clock, never steps it:

| `TIME_SYNC_ACTION` | Effect |
| --- | --- |
| `check` (default) | Read-only report of the daemon, sync state, offset from the time source, and source health |
| `prepare` | Makes `apply` step-free: disables chrony's automatic step at runtime, or slews a large offset with `adjtime()` first |
| `apply` | Backs up and writes the configuration only when the source answers, its stratum is sane, and the offset is within the safe threshold |
| `rollback` | Restores the last backup |
| `serve-local` | On the time server itself (usually the controller host): lets chrony keep serving the LAN at stratum 10 without an upstream |

Run it on a node with `sudo TIME_SYNC_ACTION=check TIME_SYNC_SERVER=<address> bash scripts/configure_time_sync_local.sh`, through the installer with `TIME_SYNC_ONLY=1`, or across nodes with `deploy_node_agent_artifact.sh --time-sync check|prepare|apply|rollback --time-server <address>`. The last line of output is always `TIME_SYNC_RESULT=...`.

## Health snapshot

Each report carries a `health` snapshot for the **Health** tab of Cluster overview:

- time sync: synchronised or not, the time source, and the clock offset, read from `timedatectl`, `chronyc`, systemd-timesyncd, or `ntpq`;
- NFS: every NFS mount in `/proc/self/mounts` and every non-`noauto` NFS entry in `/etc/fstab`, with reachability and `statfs` latency;
- the number of processes in uninterruptible sleep (D state) and the length of the report backlog;
- kernel and NVIDIA driver versions, and the number of `NVRM: Xid` lines in `dmesg`;
- size and usage of every local filesystem, skipping pseudo filesystems, `/boot`, snaps, and container storage.

Every probe has a 2-second timeout and leaves its field empty when it fails. A mount whose previous `statfs` is still blocked, as on a dead NFS server, is not probed again until that call returns. GPU ECC and PCIe link fields come from a separate `nvidia-smi` query; if the driver rejects it, those fields are left out for 30 minutes and the regular GPU metrics are unaffected. When a GPU falls off the bus, the agent still reports every GPU `nvidia-smi` can read, so the controller can compare reported and expected GPU counts.

## Operating the service

```bash
sudo systemctl status gpu-node-agent
sudo systemctl restart gpu-node-agent
sudo journalctl -u gpu-node-agent -f
```

## Troubleshooting

**The node does not appear in the controller.** Check `CONTROLLER_URL` reachability from the node, confirm `AGENT_TOKEN` matches the controller configuration, and look for `401` responses in the journal. If `agent_node_token_enforce` is on, the token must be the one registered for this exact `NODE_ID`.

**GPU usage is missing.** Confirm `nvidia-smi --query-compute-apps=pid,used_memory --format=csv` works as root. Raise `GPU_COMMAND_TIMEOUT_SECONDS` on nodes where the driver is slow to respond.

**CPU limits are not applied.** Check that systemd exposes the user slice: `systemctl show user-$(id -u <user>).slice -p CPUQuota`. Nodes without systemd need cgroup v2 mounted and writable.

**Duplicate charges after a retry.** Reports carry a globally unique `report_id`, and the controller deduplicates on it. If you see duplicates, verify the node is not running two agent instances.

**Users cannot log in after enabling the guard.** Set `SSH_GUARD_FAIL_OPEN=1` temporarily, or add the account to `SSH_GUARD_EXCLUDE_USERS`, and confirm the registry lists are syncing.

See [Troubleshooting](troubleshooting.md) for controller-side symptoms.
