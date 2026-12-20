<template>
  <div class="notify-page">
    <el-card v-if="meta?.preferences" class="mb">
      <template #header>
        <div class="head-row">
          <div class="head-title">
            <el-icon><Setting /></el-icon>
            <span>个人通知规则</span>
          </div>
        </div>
      </template>
      <el-form inline>
        <el-form-item label="积分不足预警阈值">
          <el-input-number
            v-model="pointsLowThreshold"
            :min="0"
            :max="1000000"
            :step="10"
            :precision="2"
            style="width: 180px"
          />
        </el-form-item>
        <el-form-item>
          <el-button type="primary" :loading="savingPrefs" @click="savePreferences">保存阈值</el-button>
        </el-form-item>
      </el-form>
      <div class="pref-hint">
        当通用+结转余额从该阈值以上降到该值（含）以下时，会通过你已订阅「积分不足预警」的通道推送一次；充值恢复高于阈值后自动重新布防。填 0 关闭。
      </div>
    </el-card>

    <el-card class="mb">
      <template #header>
        <div class="head-row">
          <div class="head-title">
            <el-icon><Bell /></el-icon>
            <span>消息通知通道（Telegram / Bark / Webhook）</span>
          </div>
          <div class="head-actions">
            <el-button :loading="loading" @click="reloadAll">刷新</el-button>
            <el-button
              type="primary"
              :disabled="!meta || meta.events.length === 0 || (meta.max_channels > 0 && channels.length >= meta.max_channels)"
              @click="openCreate"
            >
              新增通道
            </el-button>
          </div>
        </div>
      </template>

      <el-alert v-if="error" :title="error" type="error" show-icon class="mb" />
      <el-alert
        type="info"
        :closable="false"
        show-icon
        class="mb"
        :title="pageIntroText"
      />

      <el-table v-loading="loading" :data="channels" border stripe empty-text="暂未配置通知通道">
        <el-table-column prop="name" label="通道名称" min-width="140" />
        <el-table-column label="类型" width="125">
          <template #default="{ row }">
            <el-tag :type="channelTypeTag(row.channel_type)" effect="plain">{{ channelTypeLabel(row.channel_type) }}</el-tag>
          </template>
        </el-table-column>
        <el-table-column v-if="!isUserMode" label="作用域 / 归属" width="160">
          <template #default="{ row }">
            <el-tag v-if="row.scope === 'global'" type="warning" size="small" effect="dark" class="mr-6">全局</el-tag>
            <el-tag v-else type="info" size="small" effect="plain" class="mr-6">个人</el-tag>
            <span class="owner-text">{{ row.owner_username }}</span>
          </template>
        </el-table-column>
        <el-table-column label="目标摘要" min-width="190">
          <template #default="{ row }">
            <span class="mono-text">{{ summarizeChannelTarget(row) }}</span>
          </template>
        </el-table-column>
        <el-table-column label="夜间免打扰" width="145">
          <template #default="{ row }">
            <el-tag v-if="row.quiet_hours_enabled" size="small" type="info" effect="plain">
              {{ formatHour(row.quiet_start_hour) }} - {{ formatHour(row.quiet_end_hour) }}
            </el-tag>
            <span v-else class="muted">未开启</span>
          </template>
        </el-table-column>
        <el-table-column label="订阅事件与优先级" min-width="240">
          <template #default="{ row }">
            <div class="event-tags">
              <el-tag
                v-for="ev in row.subscribed_events"
                :key="ev"
                size="small"
                :type="priorityTagType(channelEventPriority(row, ev))"
                effect="plain"
              >
                {{ eventLabel(ev) }} · {{ priorityShortLabel(channelEventPriority(row, ev)) }}
              </el-tag>
            </div>
          </template>
        </el-table-column>
        <el-table-column label="启用" width="80" align="center">
          <template #default="{ row }">
            <el-switch
              :model-value="row.enabled"
              :loading="togglingId === row.channel_id"
              @change="(val: any) => toggleEnabled(row, Boolean(val))"
            />
          </template>
        </el-table-column>
        <el-table-column label="操作" width="210" fixed="right">
          <template #default="{ row }">
            <el-button size="small" :loading="testingId === row.channel_id" @click="sendTest(row)">测试</el-button>
            <el-button size="small" type="primary" plain @click="openEdit(row)">编辑</el-button>
            <el-button size="small" type="danger" plain @click="removeChannel(row)">删除</el-button>
          </template>
        </el-table-column>
      </el-table>
    </el-card>

    <el-card>
      <template #header>
        <div class="head-row">
          <div class="head-title">
            <el-icon><List /></el-icon>
            <span>最近投递记录</span>
          </div>
          <div class="head-actions">
            <el-select v-model="deliveryChannelFilter" clearable placeholder="全部通道" style="width: 200px" @change="loadDeliveries">
              <el-option v-for="ch in channels" :key="ch.channel_id" :label="`${ch.name} (${ch.owner_username})`" :value="ch.channel_id" />
            </el-select>
            <el-button :loading="deliveriesLoading" @click="loadDeliveries">刷新记录</el-button>
          </div>
        </div>
      </template>

      <el-table v-loading="deliveriesLoading" :data="deliveries" border stripe empty-text="暂无投递记录">
        <el-table-column label="时间" width="165">
          <template #default="{ row }">{{ fmtTime(row.created_at) }}</template>
        </el-table-column>
        <el-table-column label="通道" min-width="145">
          <template #default="{ row }">
            <div>{{ row.channel_name }}</div>
            <small class="muted">{{ channelTypeLabel(row.channel_type) }} · {{ row.owner_username }}</small>
          </template>
        </el-table-column>
        <el-table-column label="事件" width="140">
          <template #default="{ row }">
            <el-tag size="small" effect="plain">{{ eventLabel(row.event_type) }}</el-tag>
          </template>
        </el-table-column>
        <el-table-column label="优先级" width="90" align="center">
          <template #default="{ row }">
            <el-tag size="small" :type="priorityTagType(row.priority)" effect="plain">{{ priorityShortLabel(row.priority) }}</el-tag>
          </template>
        </el-table-column>
        <el-table-column prop="title" label="标题" min-width="200" show-overflow-tooltip />
        <el-table-column label="状态" width="95" align="center">
          <template #default="{ row }">
            <el-tag :type="deliveryStatusTag(row.status)" size="small">{{ deliveryStatusLabel(row.status) }}</el-tag>
          </template>
        </el-table-column>
        <el-table-column label="重试 / HTTP" width="110" align="center">
          <template #default="{ row }">{{ row.attempts }} 次 / {{ row.http_status || "-" }}</template>
        </el-table-column>
        <el-table-column prop="last_error" label="错误信息" min-width="170" show-overflow-tooltip />
      </el-table>
    </el-card>

    <el-dialog
      v-model="dialogVisible"
      :title="editingChannel ? '编辑通知通道' : '新增通知通道'"
      width="680px"
      destroy-on-close
    >
      <el-form label-position="top">
        <el-row :gutter="12">
          <el-col :span="12">
            <el-form-item label="通道名称" required>
              <el-input v-model="form.name" maxlength="120" placeholder="例如：管理员 Telegram 群 / 我的 Bark" />
            </el-form-item>
          </el-col>
          <el-col :span="12">
            <el-form-item label="通道类型" required>
              <el-select v-model="form.channel_type" style="width: 100%">
                <el-option value="telegram" label="Telegram Bot" />
                <el-option value="bark" label="Bark (iOS)" />
                <el-option value="webhook" label="通用 Webhook" />
              </el-select>
            </el-form-item>
          </el-col>
        </el-row>

        <el-row :gutter="12">
          <el-col v-if="meta?.can_manage_global" :span="12">
            <el-form-item label="作用域">
              <el-radio-group v-model="form.scope">
                <el-radio value="personal">个人通道</el-radio>
                <el-radio value="global">全局通道</el-radio>
              </el-radio-group>
            </el-form-item>
          </el-col>
          <el-col :span="meta?.can_manage_global ? 12 : 24">
            <el-form-item label="启用状态">
              <el-switch v-model="form.enabled" active-text="启用" inactive-text="停用" />
            </el-form-item>
          </el-col>
        </el-row>

        <div class="quiet-box mb">
          <div class="quiet-head">
            <el-switch v-model="form.quiet_hours_enabled" active-text="开启夜间免打扰" inactive-text="不限制时段" />
            <div v-if="form.quiet_hours_enabled" class="quiet-range">
              <el-select v-model="form.quiet_start_hour" size="small" style="width: 96px">
                <el-option v-for="h in hourOptions" :key="h" :label="formatHour(h)" :value="h" />
              </el-select>
              <span>至</span>
              <el-select v-model="form.quiet_end_hour" size="small" style="width: 96px">
                <el-option v-for="h in hourOptions" :key="h" :label="formatHour(h)" :value="h" />
              </el-select>
            </div>
          </div>
          <div class="quiet-hint">
            免打扰时段内（北京时间），除「紧急」外的通知将自动降级为低优先级（Bark 静默入通知栏 / Telegram 静音）。
          </div>
        </div>

        <div v-if="form.channel_type === 'telegram'">
          <el-form-item label="Bot Token" :required="!editingHasSecret">
            <el-input
              v-model="form.bot_token"
              type="password"
              show-password
              :placeholder="secretPlaceholder(editingChannel?.config.bot_token_mask, '从 @BotFather 获取的 Bot Token')"
            />
          </el-form-item>
          <el-row :gutter="12">
            <el-col :span="12">
              <el-form-item label="Chat ID" required>
                <el-input v-model="form.chat_id" placeholder="私聊或群组 Chat ID，例如 -1001234567890" />
              </el-form-item>
            </el-col>
            <el-col :span="12">
              <el-form-item label="群话题 Thread ID（可选）">
                <el-input-number v-model="form.message_thread_id" :min="0" :controls="false" style="width: 100%" placeholder="非话题群留 0" />
              </el-form-item>
            </el-col>
          </el-row>
          <el-form-item label="API Base URL（可选，支持反代）">
            <el-input v-model="form.api_base_url" placeholder="默认 https://api.telegram.org" />
          </el-form-item>
        </div>

        <div v-if="form.channel_type === 'bark'">
          <el-form-item label="Bark Device Key" :required="!editingHasSecret">
            <el-input
              v-model="form.device_key"
              type="password"
              show-password
              :placeholder="secretPlaceholder(editingChannel?.config.device_key_mask, 'Bark App 中的设备 Key')"
            />
          </el-form-item>
          <el-row :gutter="12">
            <el-col :span="12">
              <el-form-item label="Bark 服务器地址（可选）">
                <el-input v-model="form.server_url" placeholder="默认 https://api.day.app" />
              </el-form-item>
            </el-col>
            <el-col :span="12">
              <el-form-item label="推送分组 Group（可选）">
                <el-input v-model="form.group" placeholder="默认 Bursar" />
              </el-form-item>
            </el-col>
          </el-row>
          <el-form-item label="铃声 Sound（可选，低优先级静默时不响铃）">
            <el-input v-model="form.sound" placeholder="例如 bell / minuet" />
          </el-form-item>
        </div>

        <div v-if="form.channel_type === 'webhook'">
          <el-form-item label="Webhook URL" required>
            <el-input v-model="form.url" placeholder="https://example.com/webhook" />
          </el-form-item>
          <el-form-item label="签名密钥 Secret（可选，发送 X-Bursar-Signature: sha256=...）">
            <el-input
              v-model="form.secret"
              type="password"
              show-password
              :placeholder="secretPlaceholder(editingChannel?.config.secret_mask, '可选 HMAC-SHA256 签名密钥')"
            />
          </el-form-item>
          <el-form-item label="自定义请求头（可选，每行 Key: Value）">
            <el-input
              v-model="form.headers_text"
              type="textarea"
              :rows="3"
              placeholder="Authorization: Bearer your-token"
            />
          </el-form-item>
        </div>

        <el-form-item label="订阅事件与优先级" required>
          <el-checkbox-group v-model="form.subscribed_events" class="event-check-list">
            <div v-for="ev in availableEvents" :key="ev.key" class="event-check-item">
              <div class="event-check-main">
                <el-checkbox :value="ev.key">
                  <strong>{{ ev.label }}</strong>
                  <span class="event-desc">{{ ev.description }}</span>
                </el-checkbox>
              </div>
              <el-select
                v-model="form.event_priorities[ev.key]"
                size="small"
                style="width: 128px; flex: 0 0 auto"
                :disabled="!form.subscribed_events.includes(ev.key)"
              >
                <el-option value="low" label="低（静默）" />
                <el-option value="normal" label="普通" />
                <el-option value="high" label="高（时效性）" />
                <el-option value="critical" label="紧急" />
              </el-select>
            </div>
          </el-checkbox-group>
        </el-form-item>
      </el-form>

      <template #footer>
        <el-button @click="dialogVisible = false">取消</el-button>
        <el-button type="primary" :loading="saving" @click="saveChannel">保存</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useRoute } from "vue-router";
import { ElMessage, ElMessageBox } from "element-plus";
import { Bell, List, Setting } from "@element-plus/icons-vue";
import {
  ApiClient,
  type AdminNotificationChannel,
  type AdminNotificationChannelUpsertPayload,
  type AdminNotificationDelivery,
  type AdminNotificationsMeta,
  type NotificationPriority,
} from "../../lib/api";
import { settingsState } from "../../lib/settingsStore";
import { authState } from "../../lib/authStore";
import { formatServerDateTime } from "../../lib/time";

const route = useRoute();
const isUserMode = computed(() => route.path.startsWith("/user/"));

const loading = ref(false);
const deliveriesLoading = ref(false);
const saving = ref(false);
const savingPrefs = ref(false);
const testingId = ref<number | null>(null);
const togglingId = ref<number | null>(null);
const error = ref("");

const meta = ref<AdminNotificationsMeta | null>(null);
const channels = ref<AdminNotificationChannel[]>([]);
const deliveries = ref<AdminNotificationDelivery[]>([]);
const deliveryChannelFilter = ref<number | undefined>(undefined);
const pointsLowThreshold = ref(100);

const dialogVisible = ref(false);
const editingChannel = ref<AdminNotificationChannel | null>(null);

const hourOptions = Array.from({ length: 24 }, (_, i) => i);

const form = ref({
  name: "",
  channel_type: "telegram" as "telegram" | "bark" | "webhook",
  scope: "personal" as "global" | "personal",
  enabled: true,
  subscribed_events: [] as string[],
  event_priorities: {} as Record<string, NotificationPriority>,
  quiet_hours_enabled: false,
  quiet_start_hour: 23,
  quiet_end_hour: 8,
  bot_token: "",
  chat_id: "",
  message_thread_id: 0,
  api_base_url: "",
  server_url: "",
  device_key: "",
  group: "Bursar",
  sound: "",
  url: "",
  secret: "",
  headers_text: "",
});

const availableEvents = computed(() => meta.value?.events ?? []);

const pageIntroText = computed(() => {
  if (isUserMode.value) {
    const limit = meta.value?.max_channels || 0;
    const limitTip = limit > 0 ? `最多可绑定 ${limit} 条个人通道。` : "";
    return `你可以在这里绑定自己的 Telegram / Bark / Webhook 通道，接收积分预警、审批结果、约卡请求与进程告警。支持按事件设置优先级与夜间免打扰。${limitTip}`;
  }
  if (meta.value?.can_manage_global) {
    return "支持配置全局通道与个人通道，每个事件可单独设定优先级并支持夜间免打扰。发送前会实时校验账号权限，撤权后自动停发。";
  }
  return "你可以在这里绑定自己的 Telegram / Bark / Webhook 个人通道，支持按事件设置优先级与夜间免打扰，仅可订阅当前账号有权限处理的事件。";
});

const editingHasSecret = computed(() => {
  const ch = editingChannel.value;
  if (!ch || ch.channel_type !== form.value.channel_type) return false;
  if (ch.channel_type === "telegram") return !!ch.config.has_bot_token;
  if (ch.channel_type === "bark") return !!ch.config.has_device_key;
  return !!ch.config.has_secret;
});

function secretPlaceholder(mask: string | undefined, fallback: string): string {
  if (editingHasSecret.value) {
    return `已保存（${mask || "****"}），留空表示不修改`;
  }
  return fallback;
}

function client() {
  return new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
}

function fmtTime(v?: string): string {
  return v ? formatServerDateTime(v) : "-";
}

function formatHour(h: number): string {
  return `${String(Number(h || 0)).padStart(2, "0")}:00`;
}

function channelTypeLabel(t: string): string {
  if (t === "telegram") return "Telegram Bot";
  if (t === "bark") return "Bark (iOS)";
  if (t === "webhook") return "Webhook";
  return t;
}

function channelTypeTag(t: string): "primary" | "success" | "warning" | "info" {
  if (t === "telegram") return "primary";
  if (t === "bark") return "success";
  return "warning";
}

function defaultEventPriority(key: string): NotificationPriority {
  const hit = availableEvents.value.find((e) => e.key === key);
  if (hit?.default_priority) return hit.default_priority;
  if (key === "node.alert" || key === "security.alert" || key === "user.announcement.published") return "low";
  if (key === "disk.usage.alert" || key === "gpu.idle.escalated" || key === "user.gpu.idle_reminder" || key === "user.gpu.available" || key === "user.points.budget_alert") return "normal";
  if (key === "user.process.killed") return "critical";
  return "high";
}

function channelEventPriority(row: AdminNotificationChannel, ev: string): NotificationPriority {
  return row.event_priorities?.[ev] || defaultEventPriority(ev);
}

function priorityShortLabel(p?: string): string {
  if (p === "low") return "低";
  if (p === "normal") return "普通";
  if (p === "high") return "高";
  if (p === "critical") return "紧急";
  return "普通";
}

function priorityTagType(p?: string): "info" | "primary" | "warning" | "danger" {
  if (p === "low") return "info";
  if (p === "high") return "warning";
  if (p === "critical") return "danger";
  return "primary";
}

function eventLabel(key: string): string {
  const hit = availableEvents.value.find((e) => e.key === key);
  if (hit) return hit.label;
  const fallback: Record<string, string> = {
    "registration.created": "新注册申请",
    "profile_change.created": "资料变更申请",
    "points_request.created": "积分申请",
    "account_request.open": "节点账号开通",
    "account_request.unbind": "节点账号解绑",
    "node.alert": "节点告警",
    "security.alert": "安全告警",
    "gpu.hardware.alert": "GPU 硬件告警",
    "disk.usage.alert": "磁盘容量预警",
    "gpu.idle.escalated": "GPU 空转升级通知",
    "user.points.low_balance": "积分不足预警",
    "user.points.budget_alert": "月度预算预警",
    "user.points_request.reviewed": "积分审批结果",
    "user.account_request.reviewed": "账号审批结果",
    "user.profile_change.reviewed": "资料审核结果",
    "user.gpu_request.incoming": "收到约卡请求",
    "user.gpu_request.responded": "约卡已回复",
    "user.process.killed": "进程终止告警",
    "user.gpu.available": "空卡提醒",
    "user.gpu.idle_reminder": "GPU 空转提醒",
    "user.announcement.published": "平台新公告",
  };
  return fallback[key] || key;
}

function deliveryStatusLabel(s: string): string {
  if (s === "sent") return "已发送";
  if (s === "pending") return "待重试";
  if (s === "failed") return "失败";
  if (s === "skipped") return "已跳过";
  return s;
}

function deliveryStatusTag(s: string): "success" | "warning" | "danger" | "info" {
  if (s === "sent") return "success";
  if (s === "pending") return "warning";
  if (s === "failed") return "danger";
  return "info";
}

function summarizeChannelTarget(row: AdminNotificationChannel): string {
  if (row.channel_type === "telegram") {
    return `chat=${row.config.chat_id || "-"} (${row.config.bot_token_mask || "****"})`;
  }
  if (row.channel_type === "bark") {
    return `${row.config.server_url || "https://api.day.app"} / ${row.config.device_key_mask || "****"}`;
  }
  return row.config.url || "-";
}

function parseHeadersText(text: string): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  for (const rawLine of String(text || "").split("\n")) {
    const line = rawLine.trim();
    if (!line) continue;
    const idx = line.indexOf(":");
    if (idx <= 0) continue;
    const k = line.slice(0, idx).trim();
    const v = line.slice(idx + 1).trim();
    if (k && v) out[k] = v;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

function formatHeadersText(headers?: Record<string, string>): string {
  if (!headers) return "";
  return Object.entries(headers)
    .map(([k, v]) => `${k}: ${v}`)
    .join("\n");
}

function buildDefaultPrioritiesMap(existing?: Record<string, NotificationPriority>): Record<string, NotificationPriority> {
  const out: Record<string, NotificationPriority> = {};
  for (const ev of availableEvents.value) {
    out[ev.key] = existing?.[ev.key] || ev.default_priority || "normal";
  }
  return out;
}

function resetForm() {
  form.value = {
    name: "",
    channel_type: "telegram",
    scope: "personal",
    enabled: true,
    subscribed_events: availableEvents.value.map((e) => e.key),
    event_priorities: buildDefaultPrioritiesMap(),
    quiet_hours_enabled: true,
    quiet_start_hour: 23,
    quiet_end_hour: 8,
    bot_token: "",
    chat_id: "",
    message_thread_id: 0,
    api_base_url: "",
    server_url: "https://api.day.app",
    device_key: "",
    group: "Bursar",
    sound: "",
    url: "",
    secret: "",
    headers_text: "",
  };
}

function openCreate() {
  editingChannel.value = null;
  resetForm();
  dialogVisible.value = true;
}

function openEdit(row: AdminNotificationChannel) {
  editingChannel.value = row;
  form.value = {
    name: row.name,
    channel_type: row.channel_type,
    scope: row.scope,
    enabled: row.enabled,
    subscribed_events: [...(row.subscribed_events ?? [])],
    event_priorities: buildDefaultPrioritiesMap(row.event_priorities),
    quiet_hours_enabled: !!row.quiet_hours_enabled,
    quiet_start_hour: Number.isFinite(row.quiet_start_hour) ? row.quiet_start_hour : 23,
    quiet_end_hour: Number.isFinite(row.quiet_end_hour) ? row.quiet_end_hour : 8,
    bot_token: "",
    chat_id: row.config.chat_id || "",
    message_thread_id: Number(row.config.message_thread_id || 0),
    api_base_url: row.config.api_base_url || "",
    server_url: row.config.server_url || "https://api.day.app",
    device_key: "",
    group: row.config.group || "Bursar",
    sound: row.config.sound || "",
    url: row.config.url || "",
    secret: "",
    headers_text: formatHeadersText(row.config.headers),
  };
  dialogVisible.value = true;
}

function buildPayload(): AdminNotificationChannelUpsertPayload {
  const f = form.value;
  const eventPriorities: Record<string, NotificationPriority> = {};
  for (const ev of f.subscribed_events) {
    eventPriorities[ev] = f.event_priorities[ev] || defaultEventPriority(ev);
  }
  const payload: AdminNotificationChannelUpsertPayload = {
    name: f.name.trim(),
    channel_type: f.channel_type,
    scope: meta.value?.can_manage_global ? f.scope : "personal",
    enabled: f.enabled,
    subscribed_events: f.subscribed_events,
    event_priorities: eventPriorities,
    quiet_hours_enabled: f.quiet_hours_enabled,
    quiet_start_hour: f.quiet_start_hour,
    quiet_end_hour: f.quiet_end_hour,
    config: {},
  };
  if (f.channel_type === "telegram") {
    payload.config = {
      bot_token: f.bot_token.trim() || undefined,
      chat_id: f.chat_id.trim(),
      message_thread_id: Number(f.message_thread_id || 0),
      api_base_url: f.api_base_url.trim() || undefined,
    };
  } else if (f.channel_type === "bark") {
    payload.config = {
      server_url: f.server_url.trim() || undefined,
      device_key: f.device_key.trim() || undefined,
      group: f.group.trim() || undefined,
      sound: f.sound.trim() || undefined,
    };
  } else {
    payload.config = {
      url: f.url.trim(),
      secret: f.secret.trim() || undefined,
      headers: parseHeadersText(f.headers_text),
    };
  }
  return payload;
}

async function savePreferences() {
  savingPrefs.value = true;
  try {
    const res = await client().userSetNotificationPreferences(Number(pointsLowThreshold.value || 0));
    if (meta.value) {
      meta.value.preferences = res.preferences;
    }
    ElMessage.success("预警阈值已保存");
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    savingPrefs.value = false;
  }
}

async function saveChannel() {
  saving.value = true;
  try {
    const payload = buildPayload();
    if (editingChannel.value) {
      if (isUserMode.value) {
        await client().userUpdateNotificationChannel(editingChannel.value.channel_id, payload);
      } else {
        await client().adminUpdateNotificationChannel(editingChannel.value.channel_id, payload);
      }
      ElMessage.success("通知通道已更新");
    } else {
      if (isUserMode.value) {
        await client().userCreateNotificationChannel(payload);
      } else {
        await client().adminCreateNotificationChannel(payload);
      }
      ElMessage.success("通知通道已创建");
    }
    dialogVisible.value = false;
    await reloadAll();
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    saving.value = false;
  }
}

async function toggleEnabled(row: AdminNotificationChannel, enabled: boolean) {
  togglingId.value = row.channel_id;
  try {
    const payload: AdminNotificationChannelUpsertPayload = {
      name: row.name,
      channel_type: row.channel_type,
      scope: row.scope,
      enabled,
      subscribed_events: row.subscribed_events,
      event_priorities: row.event_priorities,
      quiet_hours_enabled: row.quiet_hours_enabled,
      quiet_start_hour: row.quiet_start_hour,
      quiet_end_hour: row.quiet_end_hour,
      config: {
        chat_id: row.config.chat_id,
        message_thread_id: row.config.message_thread_id,
        api_base_url: row.config.api_base_url,
        server_url: row.config.server_url,
        group: row.config.group,
        sound: row.config.sound,
        level: row.config.level,
        url: row.config.url,
        headers: row.config.headers,
      },
    };
    if (isUserMode.value) {
      await client().userUpdateNotificationChannel(row.channel_id, payload);
    } else {
      await client().adminUpdateNotificationChannel(row.channel_id, payload);
    }
    row.enabled = enabled;
    ElMessage.success(enabled ? "已启用通道" : "已停用通道");
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    togglingId.value = null;
  }
}

async function sendTest(row: AdminNotificationChannel) {
  testingId.value = row.channel_id;
  try {
    if (isUserMode.value) {
      await client().userTestNotificationChannel(row.channel_id);
    } else {
      await client().adminTestNotificationChannel(row.channel_id);
    }
    ElMessage.success("测试通知发送成功");
  } catch (e: any) {
    ElMessage.error(`测试发送失败：${e?.message ?? String(e)}`);
  } finally {
    testingId.value = null;
  }
}

async function removeChannel(row: AdminNotificationChannel) {
  try {
    await ElMessageBox.confirm(`确认删除通知通道「${row.name}」吗？相关投递日志也将一并清理。`, "删除确认", {
      type: "warning",
      confirmButtonText: "删除",
      cancelButtonText: "取消",
    });
    if (isUserMode.value) {
      await client().userDeleteNotificationChannel(row.channel_id);
    } else {
      await client().adminDeleteNotificationChannel(row.channel_id);
    }
    ElMessage.success("已删除");
    await reloadAll();
  } catch {
    // cancelled
  }
}

async function loadDeliveries() {
  deliveriesLoading.value = true;
  try {
    const res = isUserMode.value
      ? await client().userNotificationDeliveries({ channel_id: deliveryChannelFilter.value, limit: 50 })
      : await client().adminNotificationDeliveries({ channel_id: deliveryChannelFilter.value, limit: 50 });
    deliveries.value = res.deliveries ?? [];
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    deliveriesLoading.value = false;
  }
}

async function reloadAll() {
  loading.value = true;
  error.value = "";
  try {
    const [m, ch] = isUserMode.value
      ? await Promise.all([client().userNotificationsMeta(), client().userNotificationChannels()])
      : await Promise.all([client().adminNotificationsMeta(), client().adminNotificationChannels()]);
    meta.value = m;
    channels.value = ch.channels ?? [];
    if (m.preferences) {
      pointsLowThreshold.value = Number(m.preferences.points_low_threshold ?? 100);
    }
    await loadDeliveries();
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    loading.value = false;
  }
}

watch(isUserMode, () => {
  deliveryChannelFilter.value = undefined;
  void reloadAll();
});

void reloadAll();
</script>

<style scoped>
.mb {
  margin-bottom: 14px;
}
.head-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}
.head-title {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  font-weight: 700;
}
.head-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}
.mr-6 {
  margin-right: 6px;
}
.owner-text {
  font-size: 13px;
  color: #334155;
}
.mono-text {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 12px;
  color: #334155;
  word-break: break-all;
}
.event-tags {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
}
.muted {
  color: #64748b;
  font-size: 12px;
}
.pref-hint {
  font-size: 12px;
  color: #64748b;
  margin-top: -6px;
}
.quiet-box {
  padding: 10px 12px;
  border: 1px solid #e2e8f0;
  border-radius: 8px;
  background: #f8fafc;
}
.quiet-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}
.quiet-range {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  font-size: 13px;
  color: #334155;
}
.quiet-hint {
  margin-top: 6px;
  font-size: 12px;
  color: #64748b;
}
.event-check-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
  width: 100%;
}
.event-check-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 6px 10px;
  border: 1px solid #e2e8f0;
  border-radius: 8px;
  background: #f8fafc;
}
.event-check-main {
  min-width: 0;
  flex: 1;
}
.event-desc {
  margin-left: 8px;
  font-size: 12px;
  color: #64748b;
}
</style>
