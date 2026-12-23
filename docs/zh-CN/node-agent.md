# Node Agent

[English](../node-agent.md) | **简体中文**

Node Agent 运行在每个 Linux 计算节点上，向控制器上报硬件、进程、GPU、磁盘、SSH 和服务状态，并执行控制器下发的策略动作。

## 为什么 Agent 不容器化

Agent 需要写入 cgroup v2、操作 systemd unit、读取主机进程表和 `/etc/passwd`、修改 SSH 配置，并访问 NVIDIA 驱动栈。把它放进容器需要开放到几乎没有隔离意义的主机权限。请用 systemd 直接安装在主机上。只有控制器提供容器镜像。

## 前置条件

先运行只读的前置检查脚本，它不会修改任何内容：

```bash
bash scripts/node_prereq_check.sh
```

节点需要满足：

- Linux 且有 systemd（推荐），或 `/sys/fs/cgroup` 下的 cgroup v2；
- 网络可达控制器的内部监听；
- GPU 节点上有 `nvidia-smi`；
- Agent 服务具备 root 权限。

## 安装

在节点上从已检出的仓库执行：

```bash
sudo env \
  NODE_ID=node-01 \
  CONTROLLER_URL=https://controller.example.org:8081 \
  AGENT_TOKEN='<node-or-global-agent-token>' \
  bash scripts/install_agent_local.sh
```

安装脚本会构建二进制、写入 `/etc/gpu-cluster/node-agent.env`、安装 `gpu-node-agent` systemd unit，并可选安装 SSH Guard 与主机安全钩子。

如不希望 token 出现在 `sudo` 参数和 `auth.log` 中，可设置 `AGENT_TOKEN_STDIN=1` 并把 token 作为标准输入的第一行传入，或用 `AGENT_TOKEN_FILE` 指向保存 token 的文件。

安装脚本还有几种只做一件事的模式。它们不需要 token，也不改环境文件、unit、sshd、PAM 和防火墙：

| 变量 | 作用 |
| --- | --- |
| `AGENT_BINARY_ONLY=1` | 安装 `PREBUILT_AGENT_BIN` 指定、校验和为 `PREBUILT_AGENT_SHA256` 的预编译二进制：校验后把当前二进制备份到 `/var/backups/gpu-node-agent`，原子替换，只重启 `gpu-node-agent`，新二进制未能稳定运行时自动回滚 |
| `ROLLBACK_AGENT_BACKUP=<路径>` 或 `latest` | 把 `/var/backups/gpu-node-agent` 中的备份换回并重启服务 |
| `TIME_SYNC_ONLY=1` | 检查或配置时间同步，见[时间同步](#时间同步) |

`scripts/deploy_node_agent_artifact.sh` 基于发布产物在整个集群中执行这些模式，见[运维手册](operations.md#node-agent)。`node-agent -version` 输出二进制的版本标签，不读取任何配置。

`NODE_ID` 是运维方选定的稳定标识，不要求是 IP 地址或 SSH 端口。一旦节点以某个标识上报，就不要再更改：用量历史、账号映射和节点专属积分都以它为键。

## 环境变量

在 `/etc/gpu-cluster/node-agent.env` 中配置。

### 必填

| 变量 | 含义 |
| --- | --- |
| `NODE_ID` | 稳定的节点标识 |
| `CONTROLLER_URL` | Agent 上报目标控制器监听的基础 URL |
| `AGENT_TOKEN` | 全局 Agent token，或 `agent_node_tokens` 中本节点的 token |

### 时间与采样

| 变量 | 默认值 | 含义 |
| --- | --- | --- |
| `INTERVAL_SECONDS` | `60` | 上报周期，控制器据此把采样折算为成本 |
| `ACTION_POLL_INTERVAL_SECONDS` | `1`（安装脚本设为 `2`） | 动作轮询周期 |
| `CPU_MIN_PERCENT` | `1.0` | 忽略 CPU 占用低于此值的进程 |
| `STATE_DIR` | 由安装脚本管理 | 本地状态目录 |

### 采集缓存

| 变量 | 默认值 | 含义 |
| --- | --- | --- |
| `LOCAL_USERS_REFRESH_SECONDS` | `900` | 本地账号列表刷新周期 |
| `LOCAL_USERS_COLLECT_TIMEOUT_SECONDS` | `8` | 采集本地账号的超时 |
| `SYSTEM_SERVICES_REFRESH_SECONDS` | `1800`（安装脚本设为 `60`） | 服务状态刷新周期 |
| `SYSTEM_SERVICES_COLLECT_TIMEOUT_SECONDS` | `8` | 采集服务状态的超时 |
| `SYSTEM_SERVICES_CHECK_UNITS` | 内置列表 | 逗号分隔的待监控 systemd unit |
| `DISK_QUOTA_REFRESH_SECONDS` | `120` | 磁盘配额刷新周期 |
| `GPU_BUS_MAP_CACHE_SECONDS` | `600` | GPU 总线 ID 映射缓存时长 |
| `GPU_INVENTORY_CACHE_SECONDS` | `1800` | GPU 清单缓存时长 |
| `GPU_COMMAND_TIMEOUT_SECONDS` | `4` | `nvidia-smi` 调用超时 |
| `HEALTH_REFRESH_SECONDS` | `60` | 诊断快照以及 GPU ECC、PCIe 字段的刷新周期 |

### 安装脚本选项

| 变量 | 默认值 | 含义 |
| --- | --- | --- |
| `ENABLE_SSH_GUARD` | `1` | 安装 SSH 登录拦截 |
| `SSH_GUARD_EXCLUDE_USERS` | `root` | 永不被拦截的账号 |
| `SSH_GUARD_FAIL_OPEN` | `0` | 控制器不可达时是否放行登录 |
| `SSH_GUARD_REALTIME_LOOKUP` | `0` | 登录时实时查询控制器而不是使用缓存 |
| `SSH_GUARD_SYNC_INTERVAL` | `10s` | 白名单/黑名单同步周期 |
| `SSH_GUARD_ENFORCE_INTERVAL` | `10s` | 在线会话巡检周期 |
| `ENABLE_HOST_SECURITY` | `1` | 安装主机安全信号采集 |
| `ENABLE_SHARED_NFS` | `0` | 挂载共享工作目录导出 |
| `SKIP_CONTROLLER_HEALTHCHECK` | `0` | 安装时跳过控制器可达性检查 |

## SSH Guard

当 `ENABLE_SSH_GUARD=1` 时，节点会基于从控制器 registry 接口同步来的白名单、黑名单和豁免名单缓存，拦截未在平台登记的账号登录。

`SSH_GUARD_FAIL_OPEN` 决定控制器不可达时的行为：

- `0`（默认）：拒绝所有非排除账号登录。更安全，但控制器故障可能导致整个集群被锁在门外。
- `1`：放行登录。安全性略低，但故障不会演变成锁定事故。

在生产节点上启用 Guard 之前，务必确保存在带外访问路径——控制台，或一个位于 `SSH_GUARD_EXCLUDE_USERS` 中且你持有密钥的账号。

## Token

先使用全局 `agent_token`，再迁移到每节点 token：

1. 在控制器上填写 `agent_node_tokens`，保持 `agent_node_token_enforce: false`；
2. 下发每节点 token 并重启 Agent；
3. 确认全部节点上报正常；
4. 设置 `agent_node_token_enforce: true` 并重启控制器。

`scripts/generate_node_agent_tokens.sh` 用于生成 token 映射。轮换全局 token 时，先把旧值放入 `agent_legacy_tokens`，滚动完成后清空。

## 积压上报与死信

控制器没有接受的上报会写入 `STATE_DIR` 下的 `pending.jsonl`。下一次实时上报成功后，Agent 每轮最多补报 30 条、最长 15 秒，并标记为补报，控制器只记录其用量、不下发动作。控制器明确拒收（`400`、`413`、`415` 或 `422`，例如早于 `metrics_max_report_age_hours` 的上报）、失败 10 次、或队列超过 500 条（从最旧的开始）时，记录会移入 `pending.dead.jsonl`。每次移动只记一行日志，死信文件超过 16 MiB 时轮转为 `pending.dead.jsonl.1`。

排除原因后，可用下面的命令把死信重新排队：

```bash
jq -c .report pending.dead.jsonl >> pending.jsonl
```

控制器按 `report_id` 去重，已经入账的上报不会被重复计费。

## 系统账号

UID 小于 1000 的账号以及 `nobody` 是系统守护进程，不是平台用户：Agent 不上报它们的进程，因此不会计费，也从不对它们或 `root` 执行清理进程类动作。对于较旧 Agent 的上报，控制器也会丢弃常见守护进程账号（`root`、`gdm`、`messagebus`、`systemd-*` 等）的进程，除非该节点上报了同名的普通账号。

## 托管 SSH 公钥

用户同步 SSH 公钥时，Agent 会更新其绑定的本地账号的 `~/.ssh/authorized_keys`。它只改写下面两个标记之间的内容，没有该区块时追加到文件末尾，其余各行原样保留：

```text
# BEGIN GPU-OPS MANAGED KEYS
# END GPU-OPS MANAGED KEYS
```

Agent 以 root 身份在用户可控的目录中操作，因此遇到以下情况会拒绝写入并报告原因：

- 节点上没有该账号，或它是 `root` 或其他系统账号；
- 家目录不属于该账号；
- `.ssh` 是符号链接、不是目录，或属于其他账号；
- `authorized_keys` 是符号链接或不是普通文件、有其他硬链接、属于其他账号、属于 root 且该账号不可读，或大于 1 MiB；
- 标记不成对：此时已无法区分托管公钥与用户自己的公钥。

新内容先写入 `.ssh` 中的临时文件（权限 `0600`，归该账号所有），再一次性替换 `authorized_keys`。组与其他用户的写权限会被去掉，否则 sshd 会忽略该文件。内容已是最新时不改动文件。

## SSH 登录提醒

Agent 每分钟取回本节点已绑定账号的未读个人消息与集群动态 SSH 横幅（`GET /api/agent/ssh-notices`），为每个账号写一份横幅到 `/run/gpuops-ssh-notices`：该目录归 root、其他用户无法列出，每个文件只有对应账号可读，消息中的控制字符会先去掉。登录脚本安装为 `/etc/profile.d/99-gpuops-notices.sh`，并在 `/etc/zsh/zprofile` 中以 `GPU-OPS SSH NOTICES` 标记维护一个区块，只在交互式登录 shell 中显示横幅。

控制器返回已启用的横幅时，Agent 会把集群横幅与使用提醒写入 `_banner.ansi`、`_banner.plain` 与 `_banner.skip`。有未读消息且不在跳过名单中的账号会得到单个合并框：上方是集群横幅，分隔线下方是个人消息；跳过名单中的账号只显示个人消息。没有未读消息的账号仍能看到集群横幅。

| 变量 | 默认值 | 作用 |
| --- | --- | --- |
| `SSH_NOTICES_ENABLED` | `true` | `false` 时删除横幅、登录脚本与 zsh 区块 |
| `SSH_NOTICES_SYNC_INTERVAL_SECONDS` | `60` | 同步间隔 |
| `SSH_NOTICES_DIR` | `/run/gpuops-ssh-notices` | 横幅目录 |
| `SSH_NOTICES_PROFILE_SCRIPT` | `/etc/profile.d/99-gpuops-notices.sh` | 登录脚本 |
| `SSH_NOTICES_ZSH_PROFILE` | `/etc/zsh/zprofile` | 写入区块的 zsh 登录文件；`off` 表示不改动 zsh |
| `SSH_NOTICES_LEGACY_BANNER` | 空 | 可选：旧静态横幅路径。动态横幅生效时改名为 `.disabled-by-gpuops`，停用或卸载时恢复；为空表示不接管旧横幅 |

安装脚本会重写 `/etc/gpu-cluster/node-agent.env`，因此这些变量请用 `sudo systemctl edit gpu-node-agent` 设置：写入 `[Service]` 与例如 `Environment=SSH_NOTICES_ENABLED=false`，再重启服务。

## 时间同步

计费窗口与补报去重都依赖节点时钟。`scripts/configure_time_sync_local.sh` 沿用节点上已在运行的守护进程（chrony、systemd-timesyncd 或 ntpd），把时间源设为 `TIME_SYNC_SERVER`，全程只平滑校正（slew），从不跳变：

| `TIME_SYNC_ACTION` | 作用 |
| --- | --- |
| `check`（默认） | 只读输出守护进程、同步状态、与时间源的偏差以及时间源状态 |
| `prepare` | 让 `apply` 不会跳变：运行时关闭 chrony 的自动跳变，或先用 `adjtime()` 平滑追赶较大的偏差 |
| `apply` | 仅当时间源有应答、stratum 合理且偏差在安全阈值内时，备份后写入配置 |
| `rollback` | 恢复最近一次备份 |
| `serve-local` | 仅用于时间源服务器本身（通常是控制节点）：没有上游时让 chrony 继续以 stratum 10 向内网提供时间 |

可在节点上执行 `sudo TIME_SYNC_ACTION=check TIME_SYNC_SERVER=<地址> bash scripts/configure_time_sync_local.sh`，也可以通过安装脚本的 `TIME_SYNC_ONLY=1`，或用 `deploy_node_agent_artifact.sh --time-sync check|prepare|apply|rollback --time-server <地址>` 批量执行。输出最后一行固定为 `TIME_SYNC_RESULT=...`。

## 诊断快照

每次上报都带有供集群总览 **巡检** 页签使用的 `health` 诊断快照：

- 时间同步：是否已同步、时间源与时钟偏差，来自 `timedatectl`、`chronyc`、systemd-timesyncd 或 `ntpq`；
- NFS：`/proc/self/mounts` 中的全部 NFS 挂载点，以及 `/etc/fstab` 中未标记 `noauto` 的 NFS 条目，含可达性与 `statfs` 延迟；
- 处于不可中断睡眠（D 状态）的进程数，以及待补报队列长度；
- 内核与 NVIDIA 驱动版本，以及 `dmesg` 中 `NVRM: Xid` 行的数量；
- 每个本地文件系统的容量与使用率，跳过伪文件系统、`/boot`、snap 与容器存储。

每项探测都有 2 秒超时，失败时对应字段留空。挂载点上一次 `statfs` 仍卡住时（例如 NFS 服务端失联），在它返回之前不会再次探测。GPU ECC 与 PCIe 链路字段来自单独的一次 `nvidia-smi` 查询；驱动不支持时这些字段缺省 30 分钟，常规 GPU 指标不受影响。GPU 掉卡时，Agent 仍上报 `nvidia-smi` 能读到的全部 GPU，控制器据此比较上报卡数与应有卡数。

## 服务运维

```bash
sudo systemctl status gpu-node-agent
sudo systemctl restart gpu-node-agent
sudo journalctl -u gpu-node-agent -f
```

## 排障

**控制器上看不到该节点。** 检查节点到 `CONTROLLER_URL` 的连通性，确认 `AGENT_TOKEN` 与控制器配置一致，并在 journal 中查找 `401`。若已开启 `agent_node_token_enforce`，token 必须是该 `NODE_ID` 注册的那一个。

**GPU 用量缺失。** 确认以 root 执行 `nvidia-smi --query-compute-apps=pid,used_memory --format=csv` 正常。驱动响应慢的节点可以调大 `GPU_COMMAND_TIMEOUT_SECONDS`。

**CPU 限制未生效。** 检查 systemd 是否暴露用户 slice：`systemctl show user-$(id -u <user>).slice -p CPUQuota`。没有 systemd 的节点需要挂载并可写 cgroup v2。

**重试后出现重复扣费。** 上报携带全局唯一 `report_id`，控制器据此去重。若仍出现重复，请确认该节点没有运行两个 Agent 实例。

**启用 Guard 后用户无法登录。** 临时设置 `SSH_GUARD_FAIL_OPEN=1`，或把账号加入 `SSH_GUARD_EXCLUDE_USERS`，并确认 registry 列表正在同步。

控制器侧的现象见[故障排查](troubleshooting.md)。
