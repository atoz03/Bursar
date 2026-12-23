// Display names for the admin audit trail (controller/audit_log.go adminAuditRouteTable).
// Unknown codes fall back to the raw code, so a new backend action still shows up.

export const AUDIT_ACTION_LABELS: Record<string, string> = {
  "admin.bootstrap": "初始化管理员",
  "user.export_csv": "导出平台用户",
  "user.import_csv": "导入平台用户",
  "user.graduation_export_csv": "导出到期账号",
  "user.graduation_reminders_send": "发送毕业提醒",
  "user.2fa_enable": "开启两步验证",
  "user.2fa_disable": "关闭两步验证",
  "user.block": "封禁用户",
  "user.unblock": "解封用户",
  "user.delete": "删除用户",
  "user.archive": "归档用户",
  "user.remove": "移除用户",
  "user.restore": "恢复用户",
  "power_user.create": "新建高级用户",
  "power_user.promote": "升为高级用户",
  "power_user.permissions": "修改高级用户权限",
  "power_user.demote": "降为普通用户",
  "power_user.delete": "删除高级用户",
  "account_request.approve": "通过账号申请",
  "account_request.reject": "驳回账号申请",
  "account_request.reopen": "重开账号申请",
  "account_request.batch_review": "批量审核账号申请",
  "registration.approve": "通过注册申请",
  "registration.reject": "驳回注册申请",
  "registration.ignore": "忽略注册申请",
  "profile_change.approve": "通过资料变更",
  "profile_change.reject": "驳回资料变更",
  "register_security.domain_upsert": "保存临时邮箱域名",
  "register_security.domain_delete": "删除临时邮箱域名",
  "points.recharge": "充值积分",
  "points.adjust": "调整积分",
  "points.batch_grant": "全员发放积分",
  "points.batch_adjust": "批量调整积分",
  "points.batch_set": "批量设置积分",
  "points.special_rule_upsert": "保存特殊规则",
  "points.special_rule_delete": "删除特殊规则",
  "points.monthly_config": "修改月度规则",
  "points.monthly_reset": "执行月初重置",
  "points_request.approve": "通过积分申请",
  "points_request.reject": "驳回积分申请",
  "price.set": "修改 GPU 单价",
  "annual_review.settings_set": "修改年度回顾设置",
  "ssh_banner.settings_set": "修改 SSH 登录横幅设置",
  "holiday.settings_set": "切换节假日活动总开关",
  "holiday.campaign_create": "新建节假日活动",
  "holiday.campaign_update": "修改节假日活动",
  "holiday.campaign_delete": "删除节假日活动",
  "ssh.whitelist_upsert": "新增白名单",
  "ssh.whitelist_delete": "删除白名单",
  "ssh.blacklist_upsert": "新增黑名单",
  "ssh.blacklist_delete": "删除黑名单",
  "ssh.exemption_upsert": "新增豁免账号",
  "ssh.exemption_delete": "删除豁免账号",
  "ssh.temporary_user_upsert": "新增临时用户",
  "ssh.temporary_user_delete": "删除临时用户",
  "node.ssh_guard_set": "切换 SSH 拦截",
  "node.ssh_exclusive_set": "修改节点独占",
  "node.view_access_set": "修改节点可见范围",
  "node.points_intercept_set": "修改积分拦截",
  "node.disk_quota_set": "修改磁盘配额",
  "node.disk_quota_apply": "下发磁盘配额",
  "node.cpu_limit_upsert": "设置 CPU 限额",
  "node.cpu_limit_delete": "删除 CPU 限额",
  "node.memory_limit_upsert": "设置内存限额",
  "node.memory_limit_delete": "删除内存限额",
  "node.gpu_visibility_upsert": "设置 GPU 可见",
  "node.gpu_visibility_delete": "删除 GPU 可见限制",
  "node.price_set": "修改节点单价",
  "node.sync_now": "立即同步节点",
  "node.ssh_disconnect_user": "断开账号 SSH",
  "node.ssh_disconnect_all": "断开全部 SSH",
  "node.kill_all_user_processes": "结束全部用户进程",
  "node.kill_user_processes": "结束账号进程",
  "node.gpu_baseline_reset": "按当前卡数重置",
  "power_rack.upsert": "保存机柜",
  "power_rack.delete": "删除机柜",
  "power_rack.node_upsert": "保存机柜节点",
  "power_rack.node_delete": "移出机柜节点",
  "account.upsert": "新增账号映射",
  "account.update": "修改账号映射",
  "account.delete": "删除账号映射",
  "account.provision": "开通节点账号",
  "account.disable": "停用节点账号",
  "account.enable": "启用节点账号",
  "account.unbind_request": "发起解绑",
  "account.bind_policy_set": "修改绑定安全策略",
  "account.bind_cooldown_unfreeze": "解除绑定冷却",
  "account.mapping_risk_clear": "清除映射风险",
  "notification_channel.create": "新建通知通道",
  "notification_channel.update": "修改通知通道",
  "notification_channel.delete": "删除通知通道",
  "ha.sync_config_set": "修改容灾同步配置",
  "ha.sync_now": "立即容灾同步",
  "ha.failover_activate": "激活故障切换",
  "settings.setup_save": "保存系统设置",
  "mail.settings_set": "修改邮件设置",
  "mail.send": "群发邮件",
  "guideline.set": "修改用户准则",
  "announcement.create": "发布公告",
  "announcement.update": "修改公告",
  "announcement.reorder": "调整公告顺序",
  "announcement.delete": "删除公告",
  "usage.retention_set": "修改用量保留天数",
  "usage.delete_range": "删除用量记录",
  "usage.export_csv": "导出用量记录",
  "usage.capacity_trend_export_csv": "导出容量趋势",
  "billing.monthly_report_export_csv": "导出月度账单",
  "audit.export_csv": "导出审计日志",
};

// Action groups are the part before the first dot; the backend filter matches a group prefix too.
export const AUDIT_GROUP_LABELS: Record<string, string> = {
  admin: "管理员",
  user: "平台用户",
  power_user: "高级用户",
  account_request: "账号申请",
  registration: "注册审核",
  profile_change: "资料审核",
  register_security: "注册安全",
  points: "积分",
  points_request: "积分申请",
  price: "单价",
  annual_review: "年度回顾",
  holiday: "节假日活动",
  ssh: "SSH 名单",
  node: "节点",
  power_rack: "机柜",
  account: "节点账号",
  notification_channel: "通知通道",
  ha: "容灾",
  settings: "系统设置",
  mail: "邮件",
  guideline: "用户准则",
  announcement: "公告",
  usage: "用量数据",
  billing: "账单",
  audit: "审计",
};

export const AUDIT_TARGET_LABELS: Record<string, string> = {
  admin: "管理员",
  user: "用户",
  deleted_user: "已删除用户",
  account_request: "账号申请",
  registration: "注册申请",
  profile_change: "资料变更",
  email_domain: "邮箱域名",
  points: "积分",
  points_request: "积分申请",
  gpu_model: "GPU 型号",
  holiday_campaign: "节假日活动",
  settings: "设置",
  ssh_list: "SSH 名单",
  node: "节点",
  power_rack: "机柜",
  node_account: "节点账号",
  notification_channel: "通知通道",
  ha: "容灾",
  announcement: "公告",
  usage: "用量",
  billing: "账单",
  audit: "审计",
};

export const AUDIT_STATUS_LABELS: Record<string, string> = {
  ok: "成功",
  error: "失败",
  denied: "拒绝",
};

export const AUDIT_ROLE_LABELS: Record<string, string> = {
  admin: "管理员",
  power_user: "高级用户",
  system: "系统",
};

export function auditActionLabel(action: string): string {
  return AUDIT_ACTION_LABELS[action] || action;
}

export function auditGroupOf(action: string): string {
  const dot = action.indexOf(".");
  return dot > 0 ? action.slice(0, dot) : action;
}

export function auditGroupLabel(group: string): string {
  return AUDIT_GROUP_LABELS[group] || group;
}

export function auditTargetLabel(targetType: string): string {
  return AUDIT_TARGET_LABELS[targetType] || targetType;
}

export function auditStatusLabel(status: string): string {
  return AUDIT_STATUS_LABELS[status] || status;
}

export function auditRoleLabel(role: string): string {
  return AUDIT_ROLE_LABELS[role] || role;
}
