# 运维指南

[English](../operations.md) | **简体中文**

已上线部署的日常生命周期、升级与恢复流程。

## 服务生命周期

### 源码部署的控制器

```bash
sudo systemctl status gpu-controller
sudo systemctl restart gpu-controller
sudo journalctl -u gpu-controller -f
```

### Docker 部署的控制器

```bash
docker compose --profile full ps
docker compose --profile full restart controller
docker compose --profile full logs -f controller
```

### Node Agent

```bash
sudo systemctl status gpu-node-agent
sudo journalctl -u gpu-node-agent -f
```

## 健康检查

| 接口 | 含义 |
| --- | --- |
| `GET /healthz` | 进程正在提供 HTTP 服务 |
| `GET /readyz` | 进程正常**且** PostgreSQL 有响应 |
| `GET /metrics` | 聚合计数器，需要运维凭据 |

```bash
curl -fsS http://127.0.0.1:8080/readyz
curl -fsS -H "Authorization: Bearer <admin_token>" http://127.0.0.1:8080/metrics
```

负载均衡与容器健康检查请使用 `/readyz`。`/healthz` 在数据库故障时仍返回成功，不能替代就绪检查。

`scripts/check_status.sh` 提供更完整的集群巡检，并读取 `CONTROLLER_URL`。

## 监控

控制器暴露一组 Prometheus 格式的计数器：

| 指标 | 含义 |
| --- | --- |
| `gpuops_controller_reports_total` | 已接受的 Agent 上报数 |
| `gpuops_controller_reports_duplicate_total` | 被判定为重复而拒绝的上报数 |
| `gpuops_controller_usage_records_total` | 写入的用量记录数 |
| `gpuops_controller_actions_notify_total` | 下发的通知动作数 |
| `gpuops_controller_actions_block_user_total` | 下发的封禁动作数 |
| `gpuops_controller_actions_unblock_user_total` | 下发的解封动作数 |
| `gpuops_controller_actions_kill_process_total` | 下发的进程终止动作数 |
| `gpuops_controller_actions_set_cpu_quota_total` | 下发的 CPU 配额动作数 |
| `gpuops_controller_actions_set_memory_limit_total` | 下发的内存限制动作数 |
| `gpuops_controller_last_report_unix` | 最近一次上报的 Unix 时间戳 |
| `gpuops_controller_reports_replay_total` | 已接受的 Agent 积压补报数 |
| `gpuops_controller_reports_replay_duplicate_total` | 已入账而被跳过的补报数 |
| `gpuops_controller_replay_usage_records_total` | 由补报写入的用量记录数 |
| `gpuops_controller_reports_rejected_4xx_total` | 以 4xx 拒收的上报数 |
| `gpuops_controller_reports_failed_5xx_total` | 以 5xx 失败的上报数 |
| `gpuops_controller_reports_too_old_total` | 因早于 `metrics_max_report_age_hours` 而以 `422` 拒收的上报数（同时计入 4xx） |
| `gpuops_controller_system_account_processes_dropped_total` | 从上报中丢弃、不计费的系统账号进程数 |
| `gpuops_controller_agent_auth_missing_token_total` | 未带 `X-Agent-Token` 的 Agent 请求数 |
| `gpuops_controller_agent_auth_invalid_token_total` | 携带未知 token 的 Agent 请求数 |
| `gpuops_controller_agent_auth_node_not_authorized_total` | token 有效但无权访问该 `node_id` 的 Agent 请求数 |

抓取需要凭据，Prometheus 任务示例：

```yaml
scrape_configs:
  - job_name: gpu-ops
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/gpuops-admin-token
    static_configs:
      - targets: ["controller.example.org:8080"]
```

请对 `gpuops_controller_last_report_unix` 落后设置告警：全集群范围的停止上报意味着计费与策略执行已经悄悄中断。

Agent 收到的 `401` 响应仍是 `{"error":"unauthorized"}`；控制器日志按来源每十分钟写一行原因：`[auth] 节点接口 401：reason=<missing_token|invalid_token|node_not_authorized> node=<id> ip=<addr> route=<path>`。未知 token 以短指纹（`token_sha8=`）标识，用错节点的 token 以其归属（`token_owner=`）标识；token 本身从不写入日志。

## 例行巡检

**每天。** 确认所有预期节点都在上报（管理端 → 节点，可查看 Agent 健康与最近上报时间）。查看安全事件。

**每周。** 处理待审核的注册与账号绑定申请。在管理端 → 集群总览查看备份与恢复演练状态。

**每月。** 确认月度积分重置按配置执行。核对价格与实际硬件清单。复核管理员账号及其权限位。

## 升级

先做数据库备份。迁移只向前执行，回滚意味着恢复备份。

`usage_records` 达到数百万行时，请在升级前预建迁移 `0100` 的索引。在启动时建索引会阻塞对该表的写入，并占用全部迁移共用的 30 秒时限：

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_usage_username_timestamp ON usage_records(username, timestamp DESC);
```

### 源码方式

```bash
git fetch --tags
git checkout <tag>
pnpm --dir web install --frozen-lockfile
pnpm --dir web build
go build -o /opt/gpu-controller/controller ./controller
sudo systemctl restart gpu-controller
curl -fsS http://127.0.0.1:8080/readyz
```

### 发布产物方式

只构建一次，再把同一份文件部署到控制器与所有节点，不在每台机器上各自编译：

```bash
bash scripts/build_release_artifacts.sh --ref <tag>      # release/<commit>-<构建时间>/
bash scripts/deploy_controller_artifact.sh --artifact release/<dir> --dry-run
bash scripts/deploy_controller_artifact.sh --artifact release/<dir>
```

`build_release_artifacts.sh` 从 `git archive` 构建，未提交或被忽略的文件不会进入产物；产物包含 `gpu-controller`、`node-agent`、`web-dist.tar.gz`、节点侧脚本、迁移清单和 `SHA256SUMS`。`deploy_controller_artifact.sh` 会按清单校验产物，并与服务启动所用检出中的迁移比对；随后做一次即时数据库备份，把当前二进制与 `web/dist` 保存到 `/var/backups/gpu-controller/<STAMP>/`，原子替换，`/healthz` 未恢复时自动回滚。`ha_sync_worker.sh` 运行期间它拒绝重启控制器。`--rollback <STAMP>` 用备份换回；数据库迁移不会回退。

### Docker 方式

```bash
git fetch --tags && git checkout <tag>
docker compose --profile full build controller
docker compose --profile full up -d controller
docker compose --profile full ps
```

### Node Agent

先升级控制器再升级 Agent。先滚动一个节点，确认上报正常后再继续。`scripts/deploy_installed_nodes_only.sh` 只对已安装 Agent 的节点执行滚动。

使用发布产物时，`scripts/deploy_node_agent_artifact.sh` 只替换二进制：

```bash
bash scripts/deploy_node_agent_artifact.sh --artifact release/<dir> --nodes node-01 --dry-run
bash scripts/deploy_node_agent_artifact.sh --artifact release/<dir> --nodes node-01
bash scripts/deploy_node_agent_artifact.sh --artifact release/<dir> --all --exclude node-01 --parallel 4
bash scripts/deploy_node_agent_artifact.sh --rollback latest --nodes node-01
```

它在每个节点上执行 `install_agent_local.sh AGENT_BINARY_ONLY=1`：校验 sha256，把旧二进制备份到 `/var/backups/gpu-node-agent`，原子替换，只重启 `gpu-node-agent`，新二进制未能稳定运行时自动回滚。它不改 token、环境文件、unit、sshd、PAM 或防火墙，并确认替换前运行的 GPU 任务都还在。结果写入 `~/gpuops-agent-deploy-reports/<时间戳>/`。同一脚本还可以用 `--time-sync check|prepare|apply|rollback --time-server <地址>` 检查和配置节点时间同步，见 [Node Agent](node-agent.md#时间同步)。

### 版本偏差

控制器接受较旧 Agent 的上报。不要用较新的 Agent 对接较旧的控制器：Agent 可能发送控制器无法识别的字段。

需要新版 Agent 的功能会逐节点提示：在 Agent 升级之前，SSH 公钥同步在该节点上会失败，原因显示在用户页面上。

## 数据库维护

控制器启动时按顺序自动执行 `database/migrations/` 中的迁移。任一迁移失败都会导致启动失败，控制器不会带着半迁移的 schema 运行。

用量记录会持续增长。请在管理端 → 进程审计的数据工具中设置进程样本保留天数，或调用保留策略接口。设为 N 天即精确保留最近 N×24 小时并持续滚动；抽屉会显示现有样本数、最早样本时间，以及保存前新窗口将删除的样本数。每日用量汇总永不清理，原始记录删除后汇总仍在。`POST /api/admin/usage/delete-range` 会不可逆地删除某个日期区间——执行前先备份，并用区间估算接口确认范围；受影响的每日汇总会精确减去被删除的记录。

容量趋势读取 `node_gpu_daily_usage`：每个节点每天一行，由控制器从原始样本汇总，永不清理。原始样本在汇总之前已被清理的日期，之后无法补齐。

遥测表（`node_runtime_snapshots`、`metric_reports`）每天在 `telemetry_prune_time` 分小批清理，见 [配置参考](configuration.md#遥测保留)。

## 密钥轮换

**Agent token。** 把当前 token 放入 `agent_legacy_tokens`，把新值设为 `agent_token`，重启控制器，向所有节点下发新 token，然后清空 `agent_legacy_tokens` 并再次重启。

**Admin token。** 修改 `admin_token` 后重启。所有持有旧值的脚本都必须同步更新，没有轮换窗口。

**Auth secret。** 修改 `auth_secret` 会立即让所有浏览器会话失效，全部用户需要重新登录。这也是强制全局登出的最快方式。

**数据库密码。** 先在 PostgreSQL 中修改，再更新 DSN（或 `GPUOPS_DATABASE_DSN`），然后重启。

## 事故处理

**Agent 停止上报。** 先检查 `/readyz`。若数据库故障，先修复数据库——没有数据库控制器无法接受上报。上报中断期间策略执行暂停。控制器未接受的上报会由 Agent 排队，在控制器恢复后补报，前提是上报时间仍在 `metrics_max_report_age_hours` 之内；Agent 本身未运行期间的用量不会被记录，也无法事后补齐。

**扣费异常。** 设置 `dry_run: true` 并重启，先停止扣费再排查。调整余额前，请把 `usage_records` 与节点实际情况比对。

**怀疑凭据泄露。** 按上文轮换对应 token。轮换 `auth_secret` 同时会强制所有人登出。检查安全事件与管理员审计记录。

**误触发大范围策略执行。** 在管理端 → 平台用户中解封受影响用户，然后设置 `dry_run: true`，直到策略修正完毕。

## 相关文档

- [备份与 HA](backup-and-ha.md)
- [故障排查](troubleshooting.md)
- [安全模型](security.md)
