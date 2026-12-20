# User Guide

**English** | [简体中文](zh-CN/user-guide.md)

You keep using SSH the way you always have. Bursar handles accounting and enforcement in the background.

## Everyday use

```bash
ssh user@node05
python train.py
```

Nothing about your workflow changes while your balance is healthy.

## Account status

| Status | What it means |
| --- | --- |
| `normal` | Full access |
| `warning` | Low balance; running jobs continue |
| `limited` | New GPU jobs are blocked by the shell hook; CPU may be throttled |
| `blocked` | Overdrawn; GPU access is disabled and CPU is heavily throttled |

If you exceed the monthly overdraft ceiling set by your administrator, all of your processes are terminated.

The node may write status files into your home directory:

| File | Meaning |
| --- | --- |
| `~/.gpu_notice` | A message from the platform |
| `~/.cpu_quota` | A CPU limit is currently applied to you |
| `~/.gpu_blocked` | You are blocked; the shell hook uses this when the controller is unreachable |

## Points

- **General points** are granted monthly according to your category (doctoral, master's, other) or an administrator's special rule.
- **Carryover points** are last month's unused general points, moved forward at the start of the month and capped by the carryover ceiling. That ceiling limits the accumulated pool, not the monthly addition.
- **Node-exclusive points** apply only to a specific node. They do not carry over and do not expire monthly.
- **Top-up points** are credits an administrator adds by hand. They never expire and the monthly reset does not touch them.

Charges are deducted in this order: **node-exclusive → carryover → general → top-up**. Only what none of them covers becomes debt in your general balance. Balances are kept to four decimal places, so small per-minute charges are not rounded away.

Your status, warnings, and limits follow your usable balance: general plus carryover plus top-up, plus a node's exclusive points on that node only. Nodes where your administrator has turned points enforcement off are free; **Node accounts** shows their GPU and CPU price as free.

## The shell hook

Your administrator may add this to your `~/.bashrc`:

```bash
source /opt/gpu-cluster/check_quota.sh
```

The hook wraps `python`, `python3`, and `nvidia-smi`. Before a command that looks like it will use a GPU — the script or `-c` snippet mentions `torch`, `tensorflow`, `jax`, or `cuda`, or `CUDA_VISIBLE_DEVICES` is set — it checks your balance.

It is deliberately reluctant to block you:

- If the controller answers, its status decides.
- If the controller is unreachable, you are blocked only when `~/.gpu_blocked` exists locally.

## Checking your balance

In the Web UI: **My balance**, which also shows points increments and usage history. The interface switches between Chinese and English with the 中 / EN button in the header or on the sign-in page, and phones get a layout with a bottom tab bar.

From a node, if your administrator has deployed the helper:

```bash
CONTROLLER_URL=https://gpu-ops.example.org balance-query
```

The balance API requires a credential. On a managed node the helper reads it from `/etc/gpu-ops/query-token`. If you get an authentication error, ask your administrator to deploy that file — it is not something you can create yourself.

## My Nodes

**My Nodes** shows the nodes your accounts are bound to. When your administrator has set a shared SSH host, **Copy SSH** copies the login command, and **Export SSH Config** writes `~/.ssh/config` entries for the accounts you choose — `HostName` is the shared host, `Port` the node's port, and the `Host` alias the node ID — so `ssh <node ID>` works directly.

If a process of yours holds GPU memory while its GPU stays idle (two hours by default), you get a GPU idle reminder; the platform never ends the process. Under **Notifications** you can also subscribe to the monthly budget alert, sent once a month when your points used reach a share of your monthly grant (80% by default).

**Free GPU Alerts**, also on **My Nodes**, tells you when GPUs open up. Pick a node or a GPU model and how many free GPUs you need. When two reports in a row meet the condition, each of your notification channels subscribed to **Free GPU Alerts** gets one message and the alert ends; add it again for another. A GPU is free when it has no compute process and less than 5% of its memory is in use. Only GPUs you may use on your bound nodes are counted, and an alert for a model needs that many on a single node. You can have five alerts active at once. An alert does not reserve anything, so log in soon after it arrives.

## SSH public keys

Under **Node accounts → SSH Public Keys** you add your public keys once and sync them to every node you have an account on, instead of editing `authorized_keys` on each node.

```bash
ssh-keygen -t ed25519          # on your own computer, if you have no key pair yet
cat ~/.ssh/id_ed25519.pub      # paste this line; never upload the file without .pub
```

You can keep up to ten keys: Ed25519, ECDSA, FIDO (`sk-`), or RSA with at least 2048 bits.

- Only the lines between `# BEGIN GPU-OPS MANAGED KEYS` and `# END GPU-OPS MANAGED KEYS` in `~/.ssh/authorized_keys` are rewritten. Keys you added yourself stay as they are; do not edit between the markers.
- A deleted key keeps working on a node until that node syncs. Offline nodes sync when they come back.
- Unbinding a node account does not remove synced keys. Delete the keys and sync before you request the unbind.
- When a sync fails, the page shows why, for example because `.ssh` or `authorized_keys` is a symbolic link, or a marker line is damaged. Fix the cause on the node, then choose **Sync** again.

## Registering and binding accounts

When the cluster blocks SSH for unregistered accounts, register before you can log in:

1. Open the controller Web UI, for example `https://gpu-ops.example.org/`.
2. Go to **User → Register**.
3. Choose one:
   - **Bind an existing account** — declare which nodes you already have accounts on and the local username on each.
   - **Request a new account** — ask an administrator to create one on a node where you have none. The form asks for your research direction, main workload, and expected usage intensity, plus optional notes.
4. Track the outcome under **My requests** (`pending` / `approved` / `rejected`).

Registration may be restricted to specific email domains and may require email verification.

## Passwords

Registration, reset, and change all require a strong password:

- 12–64 characters
- at least one uppercase letter, one lowercase letter, one digit, and one special character (for example `!@#$%^&*_-+=`)
- no spaces

You can enable TOTP two-factor authentication under your profile. Your administrator may require it.

## FAQ

**I can log in but cannot run GPU jobs.** You are probably `limited` or `blocked`. Check your balance and ask an administrator to top up.

**The controller is unreachable — am I blocked?** Not unless `~/.gpu_blocked` exists on that node. If you are blocked and believe you should not be, contact an administrator.

**I cannot SSH in at all.** The cluster likely blocks unregistered accounts. Submit a bind or new-account request in the Web UI and wait for approval.

**My job was killed.** You were overdrawn beyond the monthly ceiling, or an administrator terminated it. Your usage history shows the charges that led there.

**A CPU limit appeared out of nowhere.** Check `~/.cpu_quota`. Limits are applied automatically at `limited` and `blocked` status.
