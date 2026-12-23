# API 参考

[English](../api-reference.md) | **简体中文**

面向 Agent、节点侧辅助程序与运维脚本的 HTTP 契约。本文是重要接口的目录，不是全部路由的穷举清单。

## 鉴权

| 调用方 | 方式 |
| --- | --- |
| Node Agent | `X-Agent-Token: <token>` |
| 运维脚本 | `Authorization: Bearer <admin_token>` |
| 浏览器 | `POST /api/auth/login` 下发的 HttpOnly 会话 cookie |
| HA 对端 | `X-HA-Token: <token>` |

**CSRF。** 使用会话 cookie 鉴权时，所有非 GET 请求都必须携带 `X-CSRF-Token`，取值来自 `GET /api/auth/me` 的 `csrf_token` 字段。缺失时返回 `403 csrf_required`。

**监听归属。** 配置了 `internal_listen_addr` 时，Agent、registry 与 HA 路由只在内部监听（默认 `8081`）上提供。留空时，它们同时挂载在 Web 监听（默认 `8080`）上。

**压缩与数据新鲜度。** 请求接受 gzip 时，Web 监听会压缩 1 KB 及以上的文本与 JSON 响应。页面轮询的全集群数据——节点列表与指标、集群健康、存储、空转 GPU、我的节点——读自最多 3 秒前的快照（按账号汇总的存储用量最多 5 秒），`/api/admin` 下的任何写操作都会清空它。权限在每次请求时检查，收回的访问权限立即生效。

## 健康与指标

### `GET /healthz`

无需鉴权。进程能提供 HTTP 服务时返回 `{"ok":true}`，不检查数据库。

### `GET /readyz`

无需鉴权。返回 `{"ok":true,"database":true}`；PostgreSQL 不可达时返回 `503` 与 `{"ok":false,"database":false}`。负载均衡与容器健康检查请使用该接口。

### `GET /metrics`

需要 `admin_token`、Agent token 或管理员会话。以 Prometheus 文本格式返回聚合计数器。指标清单与抓取配置见[运维指南](operations.md)。

## 会话

### `POST /api/admin/bootstrap`

创建第一个管理员。仅在管理员表为空时允许，且只接受 `Authorization: Bearer <admin_token>`——会话无法自举。

```json
{"username":"admin","password":"<strong-password>"}
```

### `POST /api/auth/login`

```json
{"username":"admin","password":"..."}
```

返回 `{"ok":true,"role":"admin"}`，并设置 HttpOnly、`SameSite=Lax` 的会话 cookie。

### `GET /api/auth/me`

返回当前会话与 CSRF token：

```json
{"authenticated":true,"username":"admin","role":"admin","expires_at":"2026-08-14T16:00:00Z","csrf_token":"..."}
```

### `POST /api/auth/logout`

返回 `{"ok":true}` 并清除 cookie。

## Agent 上报

### `POST /api/metrics`

需要 `X-Agent-Token`。`report_id` 必填且必须全局唯一——控制器以它去重，避免 Agent 重试导致重复扣费。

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

响应：

```json
{
  "actions": [
    {"type": "notify", "username": "alice", "message": "..."},
    {"type": "set_cpu_quota", "username": "alice", "cpu_quota_percent": 50, "reason": "..."}
  ]
}
```

`node_id` 是由运维方选定的稳定标识。当存在 `(node_id, local_username)` 映射时，控制器向映射到的平台账号扣费，但动作仍以本地用户名下发，以便 Agent 执行。

把采样折算为成本时，上报中的 `interval_seconds` 优先于控制器的 `sample_interval_seconds`。

`timestamp` 早于 `metrics_max_report_age_hours` 的上报会以 `422` 拒收；没有有效 RFC 3339 时间戳的补报（`"replay": true`，Agent 处理积压时发送）同样拒收；实时上报缺少时间戳或格式不对时，按接收时间入账。不要重试 `422`：问题在记录本身。补报只记录用量，不返回动作。系统账号的进程会从上报中丢弃，永不计费。

上报还可以携带 `health` 对象——时间同步状态与偏差、NFS 挂载点的可达性与延迟、D 状态进程数、待补报条数、内核与 NVIDIA 驱动版本、NVIDIA Xid 计数以及本地挂载用量——以及逐卡的 `ecc_uncorrected`、`pcie_link_gen`、`pcie_link_gen_max`、`pcie_link_width`、`pcie_link_width_max`。不带这些字段的 Agent 照常上报，控制器保留最近一次收到的诊断快照。

### `GET /api/node/actions`

需要 `X-Agent-Token`。返回该节点的待执行动作。

### `POST /api/node/actions/:id/result`

需要 `X-Agent-Token`，且令牌须与 `node_id` 绑定。用于回执持久化的节点账号动作（创建账号、UID/GID 对齐或 SSH 公钥同步）。这类动作带有仅对单次投递有效的 `action_token`。

```json
{"node_id":"node-01","action_token":"<delivery token>","success":true,"error":""}
```

令牌已过期或已被新投递取代的回执返回 `200` 且 `"accepted": false`，不会改变动作状态。60 秒租约内未回执的投递会重新下发，直至达到该动作的重试上限。

### 节点动作 `sync_ssh_keys`

更新本地账号 `~/.ssh/authorized_keys` 中的托管区块。Agent 在节点上的检查见 [Node Agent](node-agent.md#托管-ssh-公钥)。

```json
{"type":"sync_ssh_keys","action_id":42,"action_token":"<delivery token>","username":"alice","ssh_public_keys":["ssh-ed25519 AAAA..."]}
```

`ssh_public_keys` 是用户登记的全部公钥，每项为不含选项与注释的“类型 base64”。空数组表示移除托管区块，缺少该字段视为错误。每个节点账号最多有一个未完成的同步，再次同步会替换其内容；最多投递 5 次，离线节点在恢复上线后收到。同一账号还有未完成的开通任务时，公钥同步会等待它结束，因为开通会整份重写该文件。早于此动作的 Agent 会报告“未知动作”，在升级该 Agent 之前同步会失败。

### `GET /api/agent/ssh-notices?node_id=node-01`

返回本节点已绑定账号的未读个人消息，用于 [SSH 登录提醒](node-agent.md#ssh-登录提醒)。鉴权同 `/api/metrics`，节点专属令牌只能查询自己的 `node_id`。接口只读，HA 备机上同样可用。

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

`users` 只含在本节点有账号绑定且有未读消息的账号，超级管理员以及绑定到不存在平台账号的用户名不返回。`notices` 最多 5 条，`critical` 在前、同级按时间倒序，`body` 最多 300 字；其余只计入 `unread_count`。`has_realtime_channel`、`has_notification_email` 与个人消息接口的同名字段一致。`public_base_url` 未设置时为空。响应还带有 `banner`（旧版控制器不返回）：`enabled`、`title`、`theme`、`subtitle`、`ascii_art`、`policy_lines`、`skip_users`；活动进行中且开启 `show_holiday` 时附带公开的 `holiday` 对象（`name`、`discount_enabled`、`discount_rate`、`start_at`、`end_at`、`atmosphere_effect`），绝不包含自动审批规则。响应带 `ETag`（不计 `generated_at`），`If-None-Match` 相同时返回 `304`。标题与正文可能包含其他用户写的文字，显示到终端前须去掉控制字符（Agent 已如此处理）。

## 用户接口

### `GET /api/users/:username/balance`

需要 `admin_token`、Agent token、管理员会话，或该用户本人的会话。用户不存在时返回 `404`——此接口不会创建用户。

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

鉴权方式相同。`limit` 默认 200，最大 5000。

```json
{"records":[{"node_id":"node-01","username":"alice","timestamp":"2026-08-14T16:00:00Z","cpu_percent":120.5,"memory_mb":2048,"gpu_usage":"[]","cost":0.6}]}
```

### `POST /api/users/:username/recharge`

需要 `admin_token`、管理员会话，或持有 `manage_platform_users` 权限位的高级用户会话。

```json
{"amount": 100, "method": "admin"}
```

正数金额先抵扣通用积分的欠费，其余计入不过期的充值积分；负数金额修正通用积分。金额按 4 位小数取整。积分管理路由（`/api/admin/points/adjust`、`/batch-grant`、`/batch-adjust-users`、`/batch-set-users`）在 `general`、`carryover`、`node_exclusive` 之外还接受 `"scope": "topup"`；默认值仍为 `general`。

### 会话作用域的用户路由

均需会话 cookie：`GET /api/user/me`、`/me/balance`、`/me/usage`、`/me/points-increments`、`/me/profile`、`/me/profile-change-requests`、`/accounts`、`/requests`。

`GET /api/user/nodes/live` 为 **我的节点** 返回调用者已绑定的节点。每个节点带有 `ssh_host`（Setup 中设置的统一 SSH 入口，未设置时为空）和 `ssh_port`：节点编号是 1–65535 的数字时即为该编号，否则为 `22`，与开通节点账号时的约定一致。页面据此生成 **复制 SSH** 与 **导出 SSH 配置**。

### `/api/user/gpu-watches`

当前登录用户的空卡提醒。

| 路由 | 用途 |
| --- | --- |
| `GET /api/user/gpu-watches` | `watches`：进行中的提醒，以及最近 7 天触发过的提醒；另有 `active_count`、`max_active` 与 `notify_channel_count`（该用户启用且订阅了此事件的通道数，加上开启通知的浏览器数） |
| `POST /api/user/gpu-watches` | 新建提醒 |
| `DELETE /api/user/gpu-watches/:id` | 取消进行中的提醒（`"result":"cancelled"`），或移除已触发的提醒（`"removed"`） |

```json
{"target_type":"node","target_value":"node-01","min_free_gpus":2}
```

`target_type` 为 `node` 或 `gpu_model`。提醒只覆盖用户已绑定的节点，按型号订阅时须由单台节点满足。没有计算进程、且显存占用低于 5% 的 GPU 视为空闲；对用户不可见、或独享分配给他人的 GPU 不计入。连续两次实时上报满足条件时，提醒变为 `triggered`，`user.gpu.available` 写入该用户的个人消息，并向其浏览器与订阅的通道发送一次。连续次数保存在控制器内存中，重启后重新计数。HA 备机不评估提醒。

失败的请求带有 `reason`：`409` 为 `gpu_watch_duplicate` 或 `gpu_watch_limit_reached`（进行中的提醒已达 5 条）；`403` 为 `node_not_mapped` 或 `gpu_watch_role_unsupported`（管理员不接收个人事件）；`400` 为 `invalid_target_type`、`invalid_min_free_gpus`、`gpu_model_not_found` 或 `node_gpu_unknown`。

### `/api/user/ssh-keys`

当前登录用户的 SSH 公钥。

| 路由 | 用途 |
| --- | --- |
| `GET /api/user/ssh-keys` | `keys`、`max_keys`，以及 `targets`：每个已绑定节点账号的同步状态 |
| `POST /api/user/ssh-keys` | 添加公钥；`"sync": true` 时随即同步到全部已绑定账号 |
| `DELETE /api/user/ssh-keys/:id` | 删除公钥；`?sync=1` 时随即同步到全部已绑定账号 |
| `POST /api/user/ssh-keys/sync` | 同步到全部已绑定账号，或只同步 `node_ids` 中的节点；`queued` 为账号数 |

```json
{"label":"laptop","public_key":"ssh-ed25519 AAAA... me@laptop","sync":true}
```

公钥必须是单行 OpenSSH 格式：Ed25519、ECDSA P-256/384/521、FIDO（`sk-`），或至少 2048 位的 RSA。私钥、多行内容、`command=` 等选项、SSH 证书与 DSA 公钥返回 `400`；重复的公钥或第 11 把公钥返回 `409`。`targets` 的 `state` 为 `never`（尚未成功同步）、`queued`、`synced`、`outdated`（最近一次同步之后公钥有变化，或账号被重新开通过）或 `failed`（原因见 `last_error`）。`key_count` 是按最近一次成功同步计算的节点上托管公钥数。删除平台账号会一并删除其公钥，恢复账号不会恢复公钥。

### `/api/user/notifications/inbox`

发给某个账号的每条通知（`user.*` 事件，平台公告除外）都是一行，与是否绑定通道无关。已读消息保留 90 天，每人最多 500 条，每天北京时间 04:40 清理。

| 路由 | 用途 |
| --- | --- |
| `GET /api/user/notifications/inbox` | `limit`（默认 20，最大 100）、`offset`（最大 500）。返回 `items`、`total`、`unread_count`、`unread_critical`（未读且横幅未关闭的紧急消息，最多 5 条）、`has_realtime_channel`、`email_fallback`（实际会发邮件的最低优先级，或 `off`）、`has_notification_email`、`notification_email`、`notification_email_verified_at` 与 `notification_sender_email`（平台不能发信时为空） |
| `POST /api/user/notifications/inbox/read` | `{"ids":[1,2]}`（最多 200 个），或 `{"all":true,"up_to_id":120}`（更新的消息保持未读）。返回 `updated` 与 `unread_count` |
| `POST /api/user/notifications/inbox/dismiss-banner` | 请求与返回同上，只关闭紧急横幅，消息仍为未读 |

每条消息含 `id`、`event_type`、`event_label`、`priority`、`title`、`body`、`link_path`、`data`、`read_at`、`dismissed_at` 与 `created_at`。

### `/api/user/notifications/preferences`

`GET` 返回 `preferences`（`points_low_threshold`、`email_fallback_enabled`、`email_fallback_min_priority`、`notification_email`、`notification_email_verified_at` 等）、`email_fallback`（`email` 为实际收件地址，另有 `smtp_configured`、`effective`）与 `notification_sender_email`。`PUT` 只修改给出的字段，返回同上。`email_fallback_min_priority` 为 `critical`、`high`（默认）、`normal`（首次绑定常用通知邮箱后设为此值）或 `off`。

邮件兜底：个人消息没有实时通道（启用且订阅了该事件的个人通道、浏览器订阅）可以送达，或实时投递全部失败，且优先级达到设置时，发到已验证的常用通知邮箱，没有绑定时发到注册邮箱。排队 30 秒后发送，同一账号同时到期的消息合并（最多 20 条），每账号每 24 小时最多 10 封。已读、没有邮箱或平台未配置 SMTP 时跳过；自带专门邮件的事件（积分余额预警、账号开通）不重复发送。

### `/api/user/notifications/email`

普通用户与高级用户自己的通知邮箱，任意域名，填对验证码后生效。只影响通知邮件，注册邮箱不变。超级管理员返回 `403`。

| 路由 | 用途 |
| --- | --- |
| `POST .../email/send-code` | `{"email":"name@example.com"}`。发送 6 位验证码，返回 `email`（规范化后）、`sender_email` 与 `expires_in_seconds`（600）。每人 60 秒一次、每小时 5 次（发送失败也计入），超出返回 `429` 与 `retry_after_seconds` |
| `POST .../email/verify` | `{"email":"name@example.com","code":"123456"}`，与该地址最近一个未使用的验证码核对，最多输错 5 次。绑定或更换地址后返回通知设置。首次绑定时 `email_fallback_min_priority` 从默认的 `high` 改为 `normal`；`critical`、`off` 以及之后更换地址不受影响 |
| `DELETE .../email` | 解绑并作废未使用的验证码；没有绑定时也返回成功 |
| `POST .../email/test` | 向已绑定的地址发送测试邮件，30 秒一次；返回 `email` 与 `sender_email` |

失败时带 `reason`：`invalid_email`、`invalid_code`、`code_not_found`、`code_expired`、`code_locked`、`code_mismatch`、`email_not_bound`、`send_failed`（`400`），`rate_limited`（`429`），`smtp_not_configured`（`503`）。验证码只保存 SHA-256，记录保留 24 小时。

### 通知通道

`/api/user/notifications/channels` 为用户的个人通道（普通用户最多 3 个）；`/api/admin/notifications/channels` 为管理员通道，供管理员与有权限的高级用户使用。`GET` 列出，`POST` 新增，`PUT /:id` 修改，`DELETE /:id` 删除，`POST /:id/test` 测试。`config` 字段随 `channel_type` 而定；带 \* 的是密钥，读取时只返回 `has_<字段>` 与 `<字段>_mask`，修改时留空表示保留原值。

| `channel_type` | `config` 字段 |
| --- | --- |
| `telegram` | `bot_token`\*、`chat_id`、`message_thread_id`、`api_base_url` |
| `bark` | `device_key`\*、`server_url`、`group`、`sound`、`level` |
| `webhook` | `url`、`secret`\*、`headers`；请求带 `X-Bursar-Event`、`X-Bursar-Priority`，设置了密钥时带 `X-Bursar-Signature` |
| `wecom` | `webhook_url`\* |
| `feishu` | `webhook_url`\*、`secret`\*（签名校验） |
| `dingtalk` | `webhook_url`\*、`secret`\*（加签） |
| `pushplus` | `token`\*、`topic`（群组编码） |
| `serverchan` | `send_key`\*（Turbo 版） |
| `ntfy` | `topic`、`server_url`（默认 `https://ntfy.sh`）、`token`\* |

地址必须指向公网，规则见[消息通知](admin-guide.md#消息通知)，保存时检查，发送时再解析并检查每个 IP。免打扰时段的静默投递只对 Telegram、Bark、ntfy 有效，通用 Webhook 收到 `priority=low`。

### `/api/user/notifications/web-push`

标准 Web Push：内容按 RFC 8291（`aes128gcm`）加密，请求用 VAPID（ES256）签名。密钥首次使用时生成并保存在 `app_settings`，更换会使全部订阅失效。

| 路由 | 用途 |
| --- | --- |
| `GET .../web-push/vapid-key` | `public_key`，即浏览器的 `applicationServerKey` |
| `GET .../web-push/subscriptions` | `subscriptions`（`id`、`endpoint_hash`、`service`、`user_agent`、`enabled`、`last_error`、`last_success_at`、`created_at`、`updated_at`）与 `max_subscriptions`（10）；不返回推送地址与密钥，`endpoint_hash` 是推送地址的 SHA-256 |
| `POST .../web-push/subscriptions` | 浏览器的 `PushSubscription.toJSON()`，同一地址重复提交即更新。超级管理员返回 `403` |
| `DELETE .../web-push/subscriptions/:id` | 移除一个浏览器 |
| `POST .../web-push/test` | `{"id":1}` 测试指定浏览器，省略时测试全部启用的；返回 `sent` 与 `results`。15 秒一次，与通道测试共用（`429`） |

推送服务返回 `404`/`410` 的订阅被停用，90 天后删除。未送达的推送保留 24 小时。低优先级消息总是静默显示，其余非紧急消息在北京时间 23:00–08:00 静默显示。

## 注册与账号绑定

以下三个路由都需要会话 cookie。申请人取自会话，绝不取自请求体——请求中的 `billing_username` 字段会被忽略并覆盖。

### `POST /api/user/requests/bind`

申报已有的节点账号以供审核。单次最多 200 条。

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

申请在某节点上开通新账号。`node_id` 或 `local_username` 为空时会被置为 `待分配`，因此尚不确定需要哪个节点的用户也能提交申请。`message` 作为申请理由参与校验。

```json
{"node_id":"node-01","local_username":"alice","message":"申请理由"}
```

### `GET /api/user/requests`

返回调用者自己的申请。`limit` 默认 200，最大 5000。

### `POST /api/admin/requests/:id/approve` 与 `/reject`

需要审核权限。通过 `bind` 申请会写入 `user_node_accounts`，该表同时驱动计费归属与 SSH 登录校验。此外还提供 `/reopen` 与 `/batch-review`；新账号注册申请由 `POST /api/admin/registration-requests/:id/approve` 与 `/reject` 处理。

`POST /api/admin/registration-requests/:id/ignore` 把一条待审核注册申请搁置：不创建账号、不发送邮件，并释放其用户名、邮箱和学号。请求体可省略：`{"reason":"spam"}`。重复忽略返回已保存的申请；已通过或已退回的申请返回 `409`。

## 节点 registry

以下路由需要 `X-Agent-Token`，且应通过内部监听访问。

| 路由 | 用途 |
| --- | --- |
| `GET /api/registry/nodes/:node_id/users.txt` | 该节点已登记的本地用户名，每行一个 |
| `GET /api/registry/nodes/:node_id/blocked.txt` | 被拒绝的本地用户名 |
| `GET /api/registry/nodes/:node_id/exempt.txt` | 豁免的本地用户名 |
| `GET /api/registry/nodes/:node_id/guard-state` | 当前 SSH guard 状态 |
| `GET /api/registry/resolve?node_id=&local_username=` | 把本地账号解析为平台账号 |

### `POST /api/registry/bind-claim`

由请求体中的一次性绑定挑战 token 鉴权，而不是 Agent token，因为调用方是节点上的用户进程。

```json
{"token":"<challenge-token>","node_id":"node-01","local_username":"alice"}
```

## 管理员接口

### 价格

```http
POST /api/admin/prices
```

```json
{"gpu_model":"RTX 3090","price_per_minute":0.2}
```

CPU 计费使用保留型号名 `CPU_CORE`，按核分钟计价（100% CPU ≈ 1 核）。执行 `set_cpu_quota` 需要节点上有 systemd `CPUQuota` 或可写的 cgroup，且 Agent 以 root 运行。

### 进程审计

| 路由 | 用途 |
| --- | --- |
| `GET /api/admin/usage` | 用量记录、终止记录与按账号汇总的审计行（`audit_cases`）。过滤参数：`billing_username`、`local_username`、`unregistered_only=1`、`from`、`to`、`limit`（默认 200，最大 5000）；`include_records=0` 时不返回原始用量记录 |
| `GET /api/admin/usage/export.csv` | CSV 导出。额外支持 `from`、`to`、`limit`（默认 20000，最大 200000） |
| `GET /api/admin/usage/days` | 有记录的日期，含行数与预估 CSV 体积 |
| `GET /api/admin/usage/range-estimate` | 导出或删除前，预览某日期区间的行数与体积 |
| `POST /api/admin/usage/delete-range` | 不可逆地删除区间内的 `usage_records` |
| `GET /api/admin/usage/capacity-trend` | 按天、GPU 型号与节点统计的 GPU 利用率和容量，见[容量趋势](#容量趋势) |
| `GET`/`POST /api/admin/usage/retention` | 读取或设置进程样本保留天数（`retention_days`，0–3650；`0` 表示全部保留）。设为 N 天即保留最近 N×24 小时；响应包含现有样本数、最早样本时间以及该窗口将删除的样本数 |

删除请求与响应：

```json
{"from":"2026-08-01","to":"2026-08-03","billing_username":"alice","unregistered_only":false,"confirm":true}
```

```json
{"ok":true,"records_before":1200,"deleted_records":1200}
```

### 容量趋势

`GET /api/admin/usage/capacity-trend` 需要超级管理员。`days` 默认 30，取值夹在 1–90。统计区间由完整自然日（北京时间）组成，止于最近一个已汇总日，通常为昨天；开始汇总之前的日期不计入，因此响应中的 `days` 可能小于 `requested_days`。响应还包含 `from`、`to`、`generated_at`，以及：

- `summary`：`node_count`、`gpu_count`、`capacity_gpu_hours`（当前 GPU 数 × 24 × `days`）、`active_gpu_hours`、`utilization_pct`、`active_users`（有用量的账号，含未映射的本地账号）与 `points_consumed`；
- `by_node`：逐节点的同类指标，另有 `node_name`（节点上报的主机名）、`gpu_model`、`idle_pct`、`peak_day` 与 `peak_gpu_hours`；
- `by_model`：按 GPU 型号汇总的节点数、GPU 数、容量、占用卡时、利用率与积分；
- `daily`：逐日的占用卡时、容量、利用率、活跃用户与积分。

`active_gpu_hours` 是一张卡上有计算进程的时长，同一张卡上有多个进程也只计一次，因此与月度账单按进程累计的 `gpu_hours` 不同。没有 GPU 容量时 `utilization_pct` 与 `idle_pct` 为 `null`。`format=csv` 按节点导出，每个节点一行，导出会记入审计。

控制器在启动约两分钟后把 `usage_records` 汇总到 `node_gpu_daily_usage`，之后每小时检查一次：补齐缺失的日期（以原始样本的保留范围为限），并每天重算最近 8 天，以计入补报。HA 备机不汇总。

### 节点

`GET /api/admin/nodes` 返回上报状态——最近上报时间、GPU 与 CPU 进程数、最近一次上报的成本。`limit` 默认 200，最大 2000。

按节点的路由涵盖详情、价格、CPU 限制、内存限制、GPU 可见性、磁盘配额、SSH 独享、查看权限、积分拦截与安全事件。

`POST /api/admin/nodes/:id/gpu-visibility` 可把本地用户限制为 `gpu_indices` 中的 GPU，或用 `deny_all` 隐藏全部 GPU。对同一路由执行 `DELETE` 即解除限制。

```json
{"local_username":"alice","gpu_indices":[0,1],"reason":"..."}
```

```json
{"local_username":"alice","deny_all":true,"reason":"..."}
```

`POST /api/admin/nodes/:id/ssh-guard` 以 `{"enabled": true}` 开启或关闭 SSH 拦截。开启时会同时断开该节点现有的 SSH 会话，除非请求体设置 `"kick_ssh_all": false`；两种方式下新登录都会立即按新规则判定。

`GET /api/admin/users/graduation-due/export.csv` 导出预计毕业月份已到的用户，每个节点账号一行：`username`、`real_name`、`student_id`、`expected_graduation`、`overdue_months`、`platform_uid`、`node_id`、`local_username`、`node_uid`、`node_primary_gid`、`shared_node_dir`、`shared_cluster_dir`。需要平台用户管理权限。

`GET /api/admin/stats/daily` 返回运营看板使用的每日活动数据，仅包含调用者有权查看的节点。`from` 与 `to` 接受 RFC 3339 或 `YYYY-MM-DD`（仅日期的 `to` 包含当天）；默认范围为最近 30 天。所有统计路由都会拒绝超过 1830 天的区间。

### 机柜功率

以下路由均需要超级管理员。

| 路由 | 用途 |
| --- | --- |
| `GET /api/admin/power-racks` | 机柜、槽位分配、GPU 实时功耗与配置问题 |
| `POST /api/admin/power-racks` | 新建或更新机柜（`rack_code`、`name`、`capacity_w`、`slot_count`、`location`、`note`、`sort_order`） |
| `DELETE /api/admin/power-racks/:code` | 删除机柜及其槽位分配 |
| `POST /api/admin/power-racks/:code/nodes` | 把节点放入槽位（`node_id`、`slot_number`、`allocated_power_w`、`device_label`、`note`） |
| `DELETE /api/admin/power-racks/:code/nodes/:node_id` | 把节点移出机柜 |

### 集群健康

以下路由均需要超级管理员，只列事实、不给结论。

| 路由 | 用途 |
| --- | --- |
| `GET /api/admin/cluster/doctor` | 逐节点事实：在线状态与上报时延，Agent、内核与 NVIDIA 驱动版本，应有与上报 GPU 数，ECC 错误、最高温度、PCIe 降宽、Xid 计数，时间同步，NFS 挂载点，D 状态进程，待补报条数，以及根分区与最满挂载点的使用率。节点未上报的字段为 `null`；`gpu_alert` 给出告警阈值 |
| `POST /api/admin/cluster/doctor/:node_id/gpu-baseline` | 卡被永久移除后，把节点的应有 GPU 数改为当前上报的卡数。节点由 `gpu_expected_counts` 固定时返回 `409`，没有监控数据时返回 `404` |
| `GET /api/admin/storage/overview` | 全部节点的本地挂载点（按使用率从高到低），以及按绑定的平台账号合并的 `home_used_gb` 与 `quota_used_gb`。不上报逐挂载点数据的 Agent 回退到 `/`、`/home`、`/mnt` 合计，并标记 `legacy` |
| `GET /api/admin/gpu/idle-processes` | 正在跟踪的“占用显存但所在 GPU 空闲”的进程，含空转时长与提醒状态，以及空转跟踪的 `config` |

应有 GPU 数取节点上报过的最多卡数，除非 `gpu_expected_counts` 固定了它；`gpu_expected_source` 为 `observed` 或 `config`。相关通知事件：`gpu.hardware.alert`、`disk.usage.alert`、`gpu.idle.escalated`（超级管理员），以及发给进程所绑定平台用户的 `user.gpu.idle_reminder`。

### 操作审计

`GET /api/admin/audit-logs` 需要超级管理员，按时间倒序列出审计记录。过滤参数：`actor`、`action`（完整动作名如 `points.adjust`，或 `points` 这样的分组前缀）、`target_type`、`status`（`ok`、`error` 或 `denied`）、`q`（模糊匹配对象、摘要、操作人、动作、错误信息与来源 IP）、`from` 与 `to`（RFC 3339 或 `YYYY-MM-DD`；仅日期的 `to` 包含当天）、`limit`（默认 100，最大 500）、`offset`。响应包含 `logs`、`total`、动作目录 `actions` 与已知操作人 `actors`。`format=csv` 最多导出 20000 行；以 `=`、`+`、`-`、`@` 等公式字符开头的文本单元格会前置单引号，导出本身也会记入审计。

控制器记录 `controller/audit_log.go` 中 `adminAuditRouteTable` 列出的 `/api/admin` 变更路由——包括 Setup、积分、SSH 名单与拦截、节点动作与限额、账号、通知通道、容灾和平台用户等——以及 `POST /api/users/:username/recharge` 和若干 CSV 导出；成功、失败与权限不足被拒绝都会记录。请求参数写入 `after_json`，密码、令牌、私钥、提取码等字段替换为 `[redacted]`，Webhook 地址只保留主机名。审计写库失败不影响原请求。

### SSH 拦截灰度预览

`GET /api/admin/ssh-guard/dry-run` 需要超级管理员，不修改任何数据。`days` 取 1–90（默认 30），按“拦截已生效”推演每个节点——依次判断豁免名单、黑名单、节点拉取的 `users.txt` 允许名单——返回：

- `nodes`：逐节点的策略与计数，其中 `recent_auth_failures` 与 `guard_state_fetched_at` 是该节点 Agent 的 `401` 次数与最近一次成功拉取策略的时间，只保存在控制器内存中（最近 1 小时）；
- `would_impact_now`：节点最近一次上报中仍活跃（有 SSH 会话或进程）且会被断开的账号；
- `would_refuse_next_login`：`days` 天内登录过或有用量、下次登录会被拒绝的账号。

每行账号带有 `reason`：`not_in_allowlist`、`in_denylist` 或 `exclusive_other`。

### 月度账单

`GET /api/admin/billing/monthly-report` 需要超级管理员。`month` 为 `YYYY-MM`（默认北京时间当月，不接受未来月份）。响应包含 `month`、`from`、`to`、`totals`、`budget_alert_ratio`，以及每个账号一行：`gpu_hours`（来自每日用量汇总的 GPU 进程小时）、`points_spent`、`monthly_grant`（按当前月度配置计算，仅普通用户）、`spent_ratio`、`points_granted`（本月金额为正、且不是月初重置或结转的积分记录之和）、`current_balance`（通用 + 结转 + 充值，当前值）、`exclusive_balance`、`top_node_type` 与 `node_count`。`format=csv` 导出账单，导出会记入审计。

相关通知事件：`user.points.budget_alert`。普通用户当月已用积分达到月度额度 × `budget_alert_ratio` 时，写入其个人消息并按通道发送一次，每个账号每月一次。

### 公告

发布与删除（`POST /api/admin/announcements`、`DELETE /api/admin/announcements/:id`）及下列接口需要超级管理员。`GET /api/announcements` 先列置顶公告，再按 `sort_order` 从大到小、发布时间从新到旧排列。

| 路由 | 用途 |
| --- | --- |
| `PATCH /api/admin/announcements/:id` | 修改 `title`、`content`、`pinned`、`sort_order`（-1,000,000 到 1,000,000）中给出的字段，返回更新后的 `announcement`，不通知任何人 |
| `POST /api/admin/announcements/reorder` | `{"announcement_ids":[3,1,2]}`：列出的公告在本组内（置顶或未置顶）互换位置，未列出的不动，全部 `sort_order` 重新编号。以 `announcement_ids` 返回完整顺序；重复 ID 返回 `400`、未知 ID 返回 `404`，均不做修改 |

### 邮件设置

`/api/admin/mail/settings` 与 `/api/admin/mail/test` 需要超级管理员。

- `GET /api/admin/mail/settings`：主服务器（`smtp_host`、`smtp_port`、`smtp_user`、`smtp_password_set`、`from_email`、`from_name`）、`points_warning_email_threshold` 与副服务器（`backup_smtp_enabled`、`backup_smtp_mode`、`backup_smtp_host`、`backup_smtp_port`、`backup_smtp_user`、`backup_smtp_pass_set`、`backup_from_email`、`backup_from_name`）。不返回密码。
- `POST /api/admin/mail/settings`：字段同上，密码用 `smtp_pass` 与 `backup_smtp_pass` 提交，只在 `update_pass`、`update_backup_pass` 为 `true` 时写入。省略的副 SMTP 字段保持原值；`backup_from_email` 留空时用 `backup_smtp_user`，`backup_from_name` 留空时用 `from_name`。`backup_smtp_mode` 为 `fallback`（默认，先主后副）或 `notifications_first`（仅通知邮件先副后主）。
- `POST /api/admin/mail/test`：`{"username":"alice","channel":"backup"}` 向该账号的注册邮箱发测试邮件。`channel` 为 `primary`（默认）或 `backup` 时只用这一台，副 SMTP 不必启用；`auto` 与业务邮件走同一路径。返回 `email` 与 `channel`。

### HA 与备份

| 路由 | 用途 |
| --- | --- |
| `GET /api/admin/ha/status` | 主备可达性、摘要比对与一致性 |
| `GET`/`POST /api/admin/ha/sync/config` | 同步配置 |
| `GET /api/admin/ha/sync/runs` | 同步历史，含每步结果 |
| `POST /api/admin/ha/sync/now` | 触发同步；`direction` 取 `primary_to_standby` 或 `standby_to_primary` |
| `POST /api/admin/ha/failover/activate` | 仅备机可用，主机返回 `409`。请求体必须为 `{"confirm":"ACTIVATE_STANDBY"}` |
| `GET /api/admin/backup/status` | 最近快照与恢复演练状态 |

同步配置：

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

只有当 36 小时内存在一次成功备份、且 8 天内存在一次成功的隔离恢复演练时，`GET /api/admin/backup/status` 才会返回 `ready=true`。

## 趣味接口

以下均为可选功能，可分别关闭。

### 节假日活动

- `GET /api/user/holiday-active`（登录用户）：当前生效的活动，返回 `active` 与 `campaign`（`name`、`preset_key`、`start_at`、`end_at`、`discount_enabled`、`discount_rate`、`atmosphere_effect`，`auto` 已换算为具体特效）。没有生效的活动，或活动既没有折扣也没有特效时，`active` 为 `false`，`campaign` 为 `null`。
- `GET /api/admin/holidays`（超级管理员）：`holiday_mode_enabled`、`active_campaign`、`campaigns`（按开始时间倒序）与 `presets`（每个推荐节日最近一次未结束的时段：`key`、`name`、`group`、`start_at`、`end_at`、`discount_rate`、`atmosphere_effect`）。
- `PUT /api/admin/holidays/settings`：`{"holiday_mode_enabled":false}`。总开关保存在 `app_settings`，没有写入过时默认为 `true`。
- `POST /api/admin/holidays/campaigns`、`PUT /api/admin/holidays/campaigns/:id`（只改给出的字段）、`DELETE /api/admin/holidays/campaigns/:id`。活动字段：`name`（必填，最多 60 字）、`preset_key`、`start_at`、`end_at`（RFC3339 或不带时区的北京时间 `YYYY-MM-DD HH:MM:SS`，最长 366 天）、`enabled`、`discount_enabled`、`discount_rate`（0–1，默认 0.5，`0` 为免费）、`auto_approve_points_requests`、`auto_approve_max_amount`（按单笔计算，`0` 为不限）、`atmosphere_effect`（`auto`、`none`、`snow`、`lantern_fireworks`、`confetti`、`petals`、`matrix`、`halloween`、`moonlight`、`fireflies`）与 `note`（最多 500 字，仅管理员可见）。
- `GET /api/admin/holidays/campaigns/:id/audit`：`campaign`、`summary`（`request_count`、`unique_users`、`approved_points`、`users`、`usage_from`、`usage_to`、`billed_cost`、`estimated_saved`）与 `requests`（自动通过的积分申请）。

错误代码：`invalid_name`、`invalid_preset`、`invalid_window`、`invalid_discount_rate`、`invalid_max_amount`、`invalid_effect`、`invalid_note`（400）；`holiday_campaign_overlap`、`holiday_campaign_summarized`（409）；`not_found`（404）。

自动审批只处理通用积分申请：`reviewed_by` 写入 `system:holiday`，`review_note` 写入 `节假日自动审批：<活动> (#<id>)`，到账方式为 `points_holiday_temp`。这些字段只返回给超级管理员；用户与高级用户读到的 `reviewed_by` 为空，`review_note` 为 `临时假期积分：<活动>`。相关通知事件：`holiday.summary`（仅超级管理员可订阅，默认优先级 `normal`），活动结束后约一分钟发送一次，HA 备机不发送。

### 年度回顾

- `GET /api/user/annual-review/status` 与 `GET /api/user/annual-review`（登录用户）：功能是否对所选年份开放，以及本人的年度报告（用量时长、积分、活跃天数、连续天数、最忙一天、逐小时活跃、人设、常用节点与 GPU 型号、GPU 时长百分位）。关闭时返回 `403 annual_review_disabled`。
- `GET /api/admin/annual-review/settings`、`PUT /api/admin/annual-review/settings`（超级管理员）：`enabled`、`year`（2020 年起）、`greeting`（最多 200 字）。
- `GET /api/admin/annual-review/preview`（超级管理员）：按所选年份计算 `username`（默认当前管理员）的回顾，不改动设置；未知用户名会提示账号不存在。

### 动态 SSH 登录横幅

- `GET /api/admin/ssh-banner/settings`、`PUT /api/admin/ssh-banner/settings`（超级管理员）：`enabled`、`title`（默认 `Bursar`）、`theme`（`cyan`、`pink`、`festive`、`emerald`、`amber`、`violet`）、`subtitle`、`ascii_art`（最多 12 行 × 72 列）、`policy_lines`（最多 20 行）、`show_holiday` 与 `skip_users`（默认空）。`PUT` 只修改请求中出现的字段。横幅默认关闭。

## 错误响应

| 状态码 | 响应体 | 含义 |
| --- | --- | --- |
| `400` | `{"error":"..."}` | 请求格式错误或参数非法 |
| `401` | `{"error":"unauthorized"}` | 缺少或提供了无效凭据 |
| `403` | `{"error":"forbidden"}` | 已鉴权但缺少所需权限 |
| `403` | `{"error":"csrf_required"}` | 会话请求缺少匹配的 `X-CSRF-Token` |
| `404` | `{"error":"..."}` | 资源不存在 |
| `409` | `{"error":"..."}` | 状态冲突，例如在主机上执行接管 |
| `422` | `{"error":"..."}` | 请求格式正确但无法接受，例如早于 `metrics_max_report_age_hours` 的 Agent 上报 |
| `503` | `{"ok":false,"database":false}` | 就绪检查失败 |
