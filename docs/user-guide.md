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

## Holiday campaigns

During a holiday campaign, GPU and CPU charges are billed at the campaign's discount, and a dismissible banner in the top bar shows the campaign name, discount, and end time.

- The discount follows the time the usage was produced; running jobs do not need to restart, and the normal price returns when the campaign ends.
- Node unit prices still show the undiscounted rate; your usage history shows what was actually charged.
- **Temporary holiday points** credited during a campaign count as general points and reset at the start of the month.
- Some campaigns show a page effect. Use the magic-wand icon at the top right to turn effects off for this browser; nothing plays when your system requests reduced motion.

## Annual review

When your administrator opens it, **Annual Review** (`/user/annual-review`) shows a personal year-in-review story: GPU and CPU hours, points spent, active days, longest streak, busiest day, 24-hour activity, peak hour, latest active time, top node and GPU model, and a schedule persona. You can replay the story, switch pages with the arrow keys, and save a keepsake card. The card is drawn in your browser and never uploaded.

## My Nodes

**My Nodes** shows the nodes your accounts are bound to. When your administrator has set a shared SSH host, **Copy SSH** copies the login command, and **Export SSH Config** writes `~/.ssh/config` entries for the accounts you choose — `HostName` is the shared host, `Port` the node's port, and the `Host` alias the node ID — so `ssh <node ID>` works directly.

If a process of yours holds GPU memory while its GPU stays idle (two hours by default), you get a GPU idle reminder; the platform never ends the process. You also get a budget alert once a month when your points used reach a share of your monthly grant (80% by default).

**Free GPU Alerts**, also on **My Nodes**, tells you when GPUs open up. Pick a node or a GPU model and how many free GPUs you need. When two reports in a row meet the condition, one alert goes to your inbox, your browsers with notifications on, and your channels subscribed to **Free GPU Alerts** (see [Notifications](#notifications)), and the watch ends; add it again for another. A GPU is free when it has no compute process and less than 5% of its memory is in use. Only GPUs you may use on your bound nodes are counted, and an alert for a model needs that many on a single node. You can have five alerts active at once. An alert does not reserve anything, so log in soon after it arrives.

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

## Notifications

Everything that concerns you — review results, GPU requests, points warnings, terminated processes — is written to your **inbox**. The bell at the top right shows the unread count, and urgent messages such as a terminated process also show a banner. Read messages are kept for 90 days. If your real name contains no Chinese characters, the common notifications are written in English.

To hear about them without opening the platform, set up any of these on the **Notifications** page:

- **Notification email** (recommended): bind any mailbox — Gmail, Outlook, QQ Mail, or another — by entering the 6-digit code sent to it. A code is valid for 10 minutes; you can request one every 60 seconds, at most five times an hour. Add the sender address shown on the page to your allow-list or contacts, then use **Send test** to check that mail arrives. Your registration email does not change and is still used for password reset and new accounts.
- **Browser notifications**: turn them on in each browser you use. They keep arriving after you sign out, so turn them off first on a shared computer. If the page says the push service cannot be reached, use another browser or a channel.
- **Channels**: WeCom, Feishu, or DingTalk group robots, PushPlus or ServerChan (to WeChat), Telegram, Bark, ntfy, or a generic webhook. Regular users can have three, each with its own events, priority, and quiet hours. Use **Test** after saving.
- **Email fallback** (on by default): a message that no channel or browser can deliver is emailed. After you first bind a notification email, everything of normal priority and above is included. Without one, mail goes to your registration email and only high priority and above, which leaves out free GPU alerts, GPU idle reminders, budget alerts, and profile review results. You can change the level or turn it off.

When you log in to a node over SSH, the terminal also lists your unread messages, urgent ones first, up to five. When your administrator has enabled the cluster's dynamic SSH banner, the same box starts with the cluster banner and its usage reminders, followed by your personal messages. After you mark them read under the bell, they disappear within about a minute. Only you can see them, and `scp`, `rsync`, and `ssh node command` are not affected.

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
