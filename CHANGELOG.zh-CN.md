# 变更日志

[English](CHANGELOG.md) | **简体中文**

本项目的重要变化记录在此。版本发布遵循[语义化版本](https://semver.org/lang/zh-CN/)，发布内容以 GitHub Release 和对应 Git 标签为准。

## [未发布]

### 新增

- **集群健康**——集群总览为超级管理员新增 **巡检**、**存储**、**空转 GPU** 页签。Agent 上报带缓存的诊断快照（时间同步、NFS 可达性、D 状态进程、待补报条数、内核与驱动版本、Xid 计数、本地挂载；`HEALTH_REFRESH_SECONDS`）以及逐卡 ECC 与 PCIe 链路字段；控制器保存快照与每个节点的应有 GPU 数（迁移 `0096`），提供 `/api/admin/cluster/doctor`、`/api/admin/storage/overview` 与 `/api/admin/gpu/idle-processes`。
- **健康通知**——`gpu.hardware.alert`（卡数少于应有数、ECC 不可纠正错误、过热）、`disk.usage.alert`（挂载使用率预警与严重）、`gpu.idle.escalated`，以及面向用户的 `user.gpu.idle_reminder`：提醒占用显存而所在 GPU 空闲的进程属主，从不结束进程。阈值由新增的 `gpu_alert_*`、`gpu_expected_counts`、`disk_usage_*`、`gpu_idle_*` 配置项控制。
- **操作审计**——管理员与高级用户发起的变更（含 Setup、充值与 CSV 导出）记录在 `admin_audit_logs`（迁移 `0097`）中，敏感字段已脱敏，成功、失败与被拒绝都会记录。集群总览 → **审计** 可筛选和导出（`GET /api/admin/audit-logs`）。
- **SSH 拦截灰度预览**——SSH 名单 → **灰度预览** 逐节点推演开启 SSH 拦截后当前会被断开、下次登录会被拒绝的账号，并展示最近的 Agent `401` 与策略拉取时间（`GET /api/admin/ssh-guard/dry-run`）。
- **月度账单**——积分管理 → **月度账单** 按月列出每个账号的 GPU 进程小时、已用与发放积分以及余额，可导出 CSV（`GET /api/admin/billing/monthly-report`）；普通用户当月已用积分达到月度额度的 `budget_alert_ratio`（默认 `0.8`）时，发送一次 `user.points.budget_alert`。
- **导出 SSH 配置**——**我的节点** 可按统一 SSH 入口与各节点端口生成 `~/.ssh/config` 条目；`/api/user/nodes/live` 新增 `ssh_port`。
- **空卡提醒**——**我的节点** → **空卡提醒** 可订阅已绑定节点或某个 GPU 型号的空闲张数，连续两次上报满足条件后发送一次 `user.gpu.available` 通知（`/api/user/gpu-watches`，迁移 `0098`）。
- **SSH 公钥**——**节点账号** → **SSH 公钥** 为每位用户保存最多 10 把公钥，并通过持久化动作 `sync_ssh_keys` 同步到已绑定的节点账号（`/api/user/ssh-keys`，迁移 `0098`）。Agent 只改写 `authorized_keys` 中带标记的区块，遇到符号链接、硬链接或属于他人的文件时拒绝写入。
- **容量趋势**——进程审计 → **容量趋势** 按天、GPU 型号与节点展示 GPU 利用率、占用卡时、容量、活跃用户和积分，可导出 CSV（`GET /api/admin/usage/capacity-trend`）。控制器在后台按节点、按天汇总占用卡时（迁移 `0099`）。
- **个人消息**——发给用户的每条通知（平台公告除外）都进入个人收件箱，带未读角标与紧急横幅，已读保留 90 天，与是否绑定通道无关（迁移 `0101`）。
- **邮件兜底**——没有通道或浏览器能送达、且优先级达到用户设置的消息改发邮件，同一用户的消息合并（每封最多 20 条，每天最多 10 封）。
- **常用通知邮箱**——用户凭 6 位验证码绑定自己的邮箱，绑定页面与邮件提示把发件地址加入白名单（迁移 `0102`）。
- **副 SMTP**——主 SMTP 发不出时接替，可选 **通知分流** 模式，每台服务器可单独发测试邮件。
- **更多通知通道**——企业微信、飞书、钉钉、PushPlus、Server酱、ntfy，与原有的 Telegram、Bark、Webhook 并列。
- **浏览器通知**——Web Push（VAPID，RFC 8291），按浏览器分别开启。
- **SSH 登录提醒**——节点在 SSH 登录时用四面闭合的彩色横幅列出未读消息（`GET /api/agent/ssh-notices`）；设置 `public_base_url` 后附带控制台链接。
- **公告管理**——公告可置顶、排序和编辑（`PATCH /api/admin/announcements/:id`、`POST /api/admin/announcements/reorder`，迁移 `0103`）。
- **趣味：节假日活动**——新增 **趣味** 工作区（`/admin/fun?tab=holidays`，超级管理员）可安排节假日活动：GPU 与 CPU 费用同乘折扣、可选自动通过通用积分申请（记为临时假期积分）并向用户显示页面特效。提供 29 个推荐节日、时间重叠检查、总开关、审计抽屉，以及活动结束后发送一次的 `holiday.summary` 总结通知（迁移 `0104`）。
- **趣味：年度回顾**——可选的个人年度回顾页（`/user/annual-review`），展示用量时长、积分、活跃天数、连续天数、逐小时活跃、常用节点与 GPU 型号及作息人设，并带动画展示页、纪念卡片与管理员预览面板（`/api/user/annual-review`、`/api/admin/annual-review/*`）。
- **趣味：动态 SSH 登录横幅**——在 `/admin/fun?tab=ssh-banner` 配置的集群级 SSH 登录横幅（标题、副标题、六套配色主题、字符画预设、使用提醒、节日图案、跳过名单）。用户有未读个人消息时，集群横幅与个人消息合并到同一个框中，底部保留清晰的 `主机 | 用户 | 时间` 行；只有显式设置 `SSH_NOTICES_LEGACY_BANNER` 时才会接管旧静态横幅。

### 变更

- **我的节点** 的 **复制 SSH** 在节点端口不是 22 时附带 `-p <端口>`。
- 控制器以 gzip 压缩文本与 JSON 响应，允许浏览器将 `/static` 下文件名带哈希的文件缓存一年，并让 `index.html` 每次加载都重新确认，因此新版本在普通刷新后即可生效。
- 轮询全集群数据的页面在最多 3 秒内共用一次数据库读取（按账号汇总的存储用量为 5 秒）。`/api/admin` 下的任何修改都会清空缓存，权限仍在每次请求时检查。
- 按单个账号查询用量时使用新索引（迁移 `0100`）。平台用户列表的用量合计改为取自每日汇总，清理旧样本后不再变小。
- 通知投递在空闲时把轮询间隔从 5 秒逐步放慢到 30 秒，有通知入队时立即唤醒，包括低余额通知。
- Web 界面只打包实际用到的 Element Plus 组件，并且只在渲染 Markdown 的页面加载 MathJax。
- 节点 Agent 的采集开销降低：登录会话由三次 `ps` 合并为一次，`lastlog` 由逐账号执行改为一次读取全部账号，也不再为每个进程重读 `/proc/stat`。
- 个人提醒不再要求绑定通道：预算预警等都进入个人消息，空卡提醒的通道数计入开启通知的浏览器。
- 真实姓名不含汉字的用户，常见通知、兜底邮件与 SSH 登录提醒使用英文。
- 积分余额预警邮件优先发到用户绑定的常用通知邮箱。
- 重新设计了消息通知、邮件设置与公告页面。

### 修复

- 朴素样式的主按钮不再出现蓝底蓝字。
- `high_cpu_load` 安全事件只记录真正造成负载的用户并保存其占用最高的进程，不再把节点上 CPU 占用前十的用户全部列入；GPU ECC 与过热告警只列出该卡上的进程。
- 因欠费终止的进程现在会记录在案并通知属主。
- 发出的邮件带 `Date` 与 `Message-ID` 头，中文标题与发件人名称按 RFC 2047 编码（RFC 5322），SMTP 服务器无响应时超时返回，不再一直阻塞。
- 邮件启用时保存首次 Setup 不再把积分预警阈值清为 `0`（等于关闭预警）。
- Bark 通道的默认分组改为 `Bursar`。

### 安全

- 通知通道与浏览器推送只能访问公网地址：连接时再次检查每个 IP，校验后改解析也无法指向内网；重定向同样检查，不使用环境代理。`GPUOPS_ALLOW_PRIVATE_WEBHOOK_URL=1` 只对超级管理员自己的通道放开。

### 升级说明

- 迁移 `0096`–`0100` 会在启动时自动执行。`usage_records` 达到数百万行时，请先用 `CREATE INDEX CONCURRENTLY` 预建 `idx_usage_username_timestamp`，`0100` 便无需再建索引，见[运维手册](docs/zh-CN/operations.md#升级)。
- SSH 公钥同步需要本版本的节点 Agent。向旧版 Agent 的节点同步会失败，用户页面会给出提示；升级该节点后重新同步即可。
- 迁移 `0101`–`0103` 同样在启动时执行。节点 Agent 升级后才会显示 SSH 登录提醒。
- 迁移 `0104` 新增 `holiday_campaigns`，会在启动时自动执行。动态 SSH 登录横幅默认关闭；升级节点 Agent 后才能渲染并与个人消息合并。
- 依赖通知通道或浏览器推送前，请确认主控解析这些域名得到公网地址（代理的 `198.18.0.0/15` fake-ip 会被拦截），并设置真实的 `web_push_vapid_subject`，见[管理员指南](docs/zh-CN/admin-guide.md#消息通知)。

## [0.1.1] - 2026-12-14

### 修复

- **含专属积分的账号状态口径**——账号级 `status`（`users.status` 及余额/用户接口）改为按总可用积分（`通用 + 结转 + 充值 + 专属积分汇总`）判定，避免拥有充足节点专属积分的用户仍被显示为 `blocked` 或 `warning`；节点级 CPU/GPU/内存限速与扣费判定仍严格按本节点隔离。若通用三池欠费但专属积分仍可用，界面补充提示“仅专属节点可用”。
- **桌面端 Liquid Glass 滚动闪屏**——将固定网格底图调整至 `z-index: 0`（`#app` 位于 `z-index: 1`），仅在粘性顶栏与弹窗/抽屉/浮层保留带 GPU 稳层的实时 `backdrop-filter` 以避免滚动重叠重绘，并在滚动期间暂停鼠标高光更新。

## [0.1.0] - 2026-12-14

### 新增

- **机柜功率看板**（`/admin/racks`）——机柜、槽位分配、核算功率、GPU 实时功耗，并标记未上报或核算功率不足的节点。系统不预置机柜。
- **积分余额预警邮件**——在邮件设置中配置积分预警阈值；每次向下越过阈值只发送一封邮件，在事务内排队并自动重试。
- **GPU 完全不可见**——节点用户 GPU 策略除限制为部分 GPU 外，还可隐藏全部 GPU（`deny_all`）。
- **持久化节点账号动作**——创建账号与 UID/GID 对齐会持久化、按租约重试，并且只有收到节点回执才算完成（`POST /api/node/actions/:id/result`）。
- 账号开通页面新增**节点推荐面板**；新账号申请表单改为结构化字段（研究方向、主要任务、使用强度）。
- **`scripts/finish_pending_release.sh`**——一次完成备份、主控安装、commit 与迁移校验，以及主→备同步。HA 同步 worker 现在也会同步并校验迁移文件。
- **英文界面**——页头和登录页上的 中 / EN 切换。所有文案经由审校过的词典（`web/src/lib/zhToEn.dict.ts`）翻译；`web/scripts/check-ui-translations.mjs` 在 CI 中同样运行，有文案缺少英文时失败。
- **移动端布局**——手机和窄窗口使用按角色区分的底部标签栏、菜单抽屉，并以分页卡片列表代替宽表格。
- **充值积分**——管理员手动充值进入一个不过期、月初重置不触碰的积分池。充值时先抵扣通用积分欠费，扣费时最后使用（节点专属 → 结转 → 通用 → 充值）。积分路由接受 `"scope": "topup"`，余额响应与用户 CSV 备份包含 `topup_balance`。
- **免费节点**——关闭积分拦截的节点以 `billing_enabled=false` 返回，**节点账号**页把其价格显示为免费。
- **进程审计明细**——按所选范围为每个“平台用户 + 节点账号”显示一行可排序数据，展开即可查看该账号的样本与清理记录。进程样本保留精确保留最近 N×24 小时，并在保存前预览新窗口将删除的数量。
- **遥测保留**——`node_runtime_snapshots` 与 `metric_reports` 每天分小批清理（`telemetry_retention_days`、`telemetry_prune_time`、`telemetry_prune_batch_size`），`/api/metrics` 以 `422` 拒收早于 `metrics_max_report_age_hours` 的上报。
- **到期毕业 CSV**——`GET /api/admin/users/graduation-due/export.csv` 列出预计毕业月份已到用户的平台 UID、节点 UID 与 GID 以及共享目录。
- **忽略注册申请**——`POST /api/admin/registration-requests/:id/ignore` 搁置申请、不发邮件，并释放其用户名、邮箱和学号。
- **开启 SSH 拦截而不断开会话**——`POST /api/admin/nodes/:id/ssh-guard` 接受 `"kick_ssh_all": false`，开启拦截时保留现有会话。
- **发布产物**——`scripts/build_release_artifacts.sh` 从 `git archive` 一次构建控制器、Agent 与 Web 界面；`scripts/deploy_controller_artifact.sh` 与 `scripts/deploy_node_agent_artifact.sh` 带校验、备份、金丝雀、自动回滚和 `--rollback` 完成部署。
- **Agent 安装模式**——`install_agent_local.sh` 新增 `AGENT_BINARY_ONLY=1`、`ROLLBACK_AGENT_BACKUP` 与 `TIME_SYNC_ONLY=1`，并新增 `scripts/configure_time_sync_local.sh`，基于 chrony、timesyncd 或 ntpd 做不跳变的时间同步。`node-agent -version` 输出版本标签。
- **控制器指标**：补报、4xx 与 5xx 上报失败、过期上报、被丢弃的系统账号进程，以及按原因区分的 Agent 鉴权失败。
- **CI** 运行 PostgreSQL 集成测试（`GPUOPS_TEST_DATABASE_URL`）与界面翻译检查。

### 变更

- 运营看板围绕用户活动、进程时长、余额与每日趋势重新组织，并按查看者可见的节点范围统计。
- 集群状态、节点管理与界面演示完成本地化。
- 向计算节点分发工作区时不再复制 `docs/`；上一份节点部署报告会被归档而不是覆盖。
- 控制器构建会嵌入 commit、构建时间与工作区是否有改动的标记。
- 桌面端 Web 界面采用毛玻璃质感，说明文字收进 ⓘ 弹出提示，并改为整页单一滚动：表格不再固定高度，改为前端分页（桌面端每页 30 行，移动端 15 行）。首次 Setup 页面采用同样的做法。
- 余额与充值金额改为 `NUMERIC(14,4)` 存储，所有记账写入按 4 位小数取整，按分钟计的扣费不再被四舍五入吞掉。
- 账号状态、预警、限速、GPU 访问、内存限制与余额预警邮件都按可用积分（通用 + 结转 + 充值）计算；节点专属积分只在该节点计入。
- 欠费清理按节点下发，只作用于可用积分越过上限的节点，从不作用于关闭积分拦截的节点。
- 自动用量清理只删除原始 `usage_records`，每日用量汇总永久保留。手动区间删除会从汇总中精确减去被删除的记录，用户名改名时合并汇总。
- Agent 的 `401` 响应保持不变，但控制器会按来源每十分钟在日志中记录一次原因（缺少 token、未知 token、token 无权访问该节点）。
- SSH 名单页面会推荐所选节点自身的系统账号，无论是否已映射。
- `scripts/finish_pending_release.sh` 校验所有迁移均已执行，而不只是最新一个，并支持 `POSTGRES_USER` 与 `POSTGRES_DATABASE`。
- 控制器启动时，对属主与权限已经正确的共享工作目录不再调用 sudo，每轮补偿中每个账号只查询一次平台 UID。

### 修复

- 磁盘容量告警按挂载点锁存，重复上报和重启不再产生重复的严重事件，也不再计入疑似恶意用户汇总。
- 仅日期的 `to` 过滤条件按 PostgreSQL 微秒精度包含当天全部时间。
- 排队下发的节点动作与立即下发的动作使用相同的规范化内容。
- 空的 GPU 允许列表曾在多个层面被当作“无限制”；Agent 策略状态文件损坏时现在会保持已有限制，而不是解除限制。
- 移除了界面演示中残留的部署方品牌信息。
- HA 备机不再重复发送从主控数据库同步来的余额预警邮件。
- 旧版 Agent 在多字节字符中间截断命令行时，`/api/metrics` 会返回 `500`，Agent 随后每分钟重放该上报。现在命令行会在不切开字符的前提下清洗，数据错误返回 `422`。
- 上报覆盖多分钟时，GPU 时长此前只按一分钟计费；现在与 CPU 一样按上报周期折算。
- Agent 分轮有上限地补报积压（每轮 30 条、15 秒，每条最多 10 次），并把控制器拒收的上报移入 `pending.dead.jsonl`，一条坏记录不会再无限重放。
- Agent 从不上报、计费或清理系统账号（UID 小于 1000 以及 `nobody`）；控制器会从旧版 Agent 的上报中丢弃常见守护进程账号。
- 用户没有邮箱或平台账号时，余额预警标记为 skipped，不再无限重试；投递 12 次后同样停止。

### 安全

- 节点安全事件详情与可疑账号汇总在渲染前进行 HTML 转义。此前挖矿检测采集到的进程命令行可以向管理员会话注入标记。
- “完全不可见”GPU 策略会同时携带哨兵 GPU 编号，早于 `deny_all` 的旧版 Agent 也会隐藏全部 GPU，而不是解除限制。
- GPU 策略状态文件改为以 `0640` 权限原子写入，写入中断不会再留下导致后续策略更新全部失败的状态文件。
- 统计路由拒绝超过 1830 天的日期区间。
- 节点受限的看板统计不再包含查看者不可见节点上的专属积分与发放记录。
- 运维脚本通过标准输入而非进程参数向 `curl` 传递 admin token。
- 节点动作投递令牌改为常量时间比较。
- `scripts/deploy_installed_nodes_only.sh` 通过 SSH 会话的标准输入（`AGENT_TOKEN_STDIN=1`）传递 Agent token，不再作为 `sudo` 参数；每个节点的私钥解压到退出时删除的私有临时目录。
- `scripts/deploy_controller_artifact.sh` 在 HA 同步运行期间拒绝重启控制器。

### 升级说明

- 迁移 `0081`–`0089` 会在启动时自动执行。`0088` 把 `users.balance` 与 `recharge_records.amount` 改为 `NUMERIC(14,4)`，执行期间会锁住这两张表。`metric_reports` 表很大时，请在升级前用 `CREATE INDEX CONCURRENTLY` 预建 `idx_metric_reports_timestamp`，`0089` 便无需再建索引。
- `metrics_max_report_age_hours` 必须比 `telemetry_retention_days` 至少短 1 天，`telemetry_prune_time` 不能落在 02:00–03:59；默认值（168 小时、30 天、04:30）满足这两项要求。
- 请先升级节点 Agent，再升级控制器。旧版 Agent 不会回执持久化账号动作，这些动作会在达到重试上限后失败。

## [3.2.0] — 2026-08-14

首个公开版本。版本号沿用本项目内部开发时的序列，此前没有公开发布过。

### 包含内容

- **控制器** — HTTP API、策略引擎、用量计费、启动时按顺序执行的只向前迁移、定时任务，以及同源托管 Web 界面。
- **Node Agent** — 指标采集、动作执行、CPU 与内存限制、SSH 状态上报和安全信号。
- **Web 界面** — Vue 3 与 Element Plus，构建到 `web/dist` 并由控制器托管。
- **两种部署方式** — 由 systemd 托管的源码构建，以及包含 PostgreSQL 与控制器的 `docker compose` 容器方案。
- **首次 Setup** — 集中配置平台标识、注册域名、SSH 入口、价格、用户准则、SMTP 和 HA 的向导。只要有必填就绪检查未通过，它就拒绝保存。
- **双语文档** — 英文是源语言，`docs/zh-CN/` 是完整镜像，由 CI 中的 `scripts/check_docs.sh` 强制保持一致。

### 需要了解的默认值

- Web 与 API 监听默认 `8080`，内部 Agent 与 HA 监听默认 `8081`。
- 上线初期请保持 `dry_run: true`。此时记录用量并计算成本，但不扣减。
- 余额、用量与 `/metrics` 接口都需要凭据，没有任何一个是匿名开放的。
- 会话 cookie 为 `HttpOnly` 且 `SameSite=Lax`，所有非 GET 的会话请求都必须携带 `X-CSRF-Token`。
- 全部凭据比较均为常量时间比较。

### 已知限制

- HA 是运维自动化，而不是共识协议：没有 quorum、没有自动选主，也没有脑裂保护。防止出现两个同时活跃的主控制器是运维方的责任。
- 本平台不是多租户隔离边界。能够在计算节点提权到 root 的用户，可以绕过节点本地的所有策略执行。
- 迁移只向前执行。回滚意味着恢复备份。

### 从内部部署升级

- 端口从 `60039`/`60040` 调整为 `8080`/`8081`。显式配置 `listen_addr` 与 `internal_listen_addr` 即可保持原值；升级前请同步更新防火墙规则、各节点的 `CONTROLLER_URL` 以及反向代理配置。
- 节点侧辅助工具改为携带运维凭据，从 `GPUOPS_QUERY_TOKEN` 或 `/etc/gpu-ops/query-token` 读取，因为余额接口不再匿名开放。
- `docker-compose.yml` 不再内置数据库密码，请在 `.env` 中提供 `POSTGRES_PASSWORD`。

[3.2.0]: https://github.com/atoz03/Bursar/releases/tag/v3.2.0
