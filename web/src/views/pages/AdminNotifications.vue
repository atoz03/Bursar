<template>
  <div class="notify-page">
    <section class="ops-page-hero">
      <div class="ops-hero-copy">
        <div class="ops-title-row">
          <span class="ops-hero-icon"><el-icon><Bell /></el-icon></span>
          <h1>消息通知</h1>
          <InfoTip :items="pageRules" :width="320" />
        </div>
      </div>
      <GlassTabs v-model="activeTab" class="ops-hero-tabs" :items="tabs" aria-label="消息通知工作区" />
      <div class="ops-hero-actions">
        <InfoTip v-if="isMobile" :items="pageRules" :width="300" />
        <el-button :loading="loading || deliveriesLoading" @click="reloadAll">
          <el-icon v-if="!loading && !deliveriesLoading"><Refresh /></el-icon>
          <span>刷新</span>
        </el-button>
        <el-button type="primary" :disabled="!canAddChannel" @click="openCreate">
          <el-icon><Plus /></el-icon>
          <span>新增通道</span>
        </el-button>
      </div>
    </section>

    <el-alert v-if="error" :title="error" type="error" show-icon :closable="false" />

    <!-- Hidden rather than removed, so that a requested code and its countdown outlive a look at another tab. -->
    <div v-if="hasPersonalTab && meta?.preferences" v-show="activeTab === 'personal'" class="personal-grid">
      <NotificationEmailPanel
        :preferences="meta.preferences"
        :sender-email="meta.notification_sender_email || ''"
        :fallback-off="!emailFallbackOn"
        @change="onNotificationEmailChange"
      />
      <WebPushPanel />
      <el-card class="rules-card">
        <div class="rule">
          <span class="rule-label">积分不足预警阈值<InfoTip :content="THRESHOLD_RULE" /></span>
          <el-input-number v-model="pointsLowThreshold" size="small" aria-label="积分不足预警阈值" :min="0" :max="1000000" :step="10" :precision="2" />
          <el-button size="small" type="primary" plain :loading="savingThreshold" :disabled="!thresholdChanged" @click="saveThreshold">保存</el-button>
        </div>
        <div class="rule">
          <span class="rule-label">邮件兜底<InfoTip :items="EMAIL_FALLBACK_RULES" :width="340" /></span>
          <el-switch :model-value="emailFallbackOn" :loading="savingEmailFallback" aria-label="邮件兜底" @change="(on: any) => setEmailFallback(Boolean(on))" />
          <template v-if="emailFallbackOn">
            <el-select
              :model-value="meta.preferences.email_fallback_min_priority"
              :disabled="savingEmailFallback"
              aria-label="邮件兜底的最低优先级"
              class="rule-level"
              @change="(level: any) => setEmailFallback(true, level)"
            >
              <el-option value="critical" label="仅紧急" />
              <el-option value="high" label="高及以上" />
              <el-option value="normal" label="普通及以上" />
            </el-select>
            <span v-if="emailFallbackProblem" class="rule-problem">{{ emailFallbackProblem }}</span>
            <span v-else-if="!meta.preferences.notification_email_verified_at" class="muted" :title="meta.email_fallback?.email">发到注册邮箱</span>
          </template>
        </div>
      </el-card>
    </div>

    <el-card v-if="activeTab === 'channels'" class="table-card">
      <el-table v-if="!isMobile" v-loading="loading && !meta" :data="channels" row-key="channel_id" empty-text="暂无通道">
        <el-table-column label="通道" min-width="190">
          <template #default="{ row }">
            <div class="cell-main">
              <strong translate="no">{{ row.name }}</strong>
              <el-tag v-if="row.scope === 'global'" size="small" type="warning" effect="light">全局</el-tag>
            </div>
            <div class="cell-sub">
              <el-tag size="small" effect="plain" :type="channelTypeTag(row.channel_type)">{{ channelTypeLabel(row.channel_type) }}</el-tag>
              <span v-if="!isUserMode" translate="no">{{ row.owner_username }}</span>
            </div>
          </template>
        </el-table-column>
        <el-table-column label="目标" min-width="190">
          <template #default="{ row }"><div class="mono-text two-lines" :title="summarizeChannelTarget(row)">{{ summarizeChannelTarget(row) }}</div></template>
        </el-table-column>
        <el-table-column label="订阅事件" min-width="230">
          <template #default="{ row }">
            <ChannelEvents :events="channelEvents(row)" />
          </template>
        </el-table-column>
        <el-table-column label="免打扰" width="118">
          <template #default="{ row }">
            <span v-if="row.quiet_hours_enabled" class="number-text">{{ `${formatHour(row.quiet_start_hour)}–${formatHour(row.quiet_end_hour)}` }}</span>
            <span v-else class="muted">-</span>
          </template>
        </el-table-column>
        <el-table-column label="启用" width="70">
          <template #default="{ row }">
            <el-switch :model-value="row.enabled" size="small" :loading="togglingId === row.channel_id" aria-label="启用" @change="(val: any) => toggleEnabled(row, Boolean(val))" />
          </template>
        </el-table-column>
        <el-table-column label="操作" width="152">
          <template #default="{ row }">
            <div class="row-actions">
              <el-button link type="primary" :loading="testingId === row.channel_id" @click="sendTest(row)">测试</el-button>
              <el-button link type="primary" @click="openEdit(row)">编辑</el-button>
              <el-button link type="danger" @click="removeChannel(row)">删除</el-button>
            </div>
          </template>
        </el-table-column>
      </el-table>

      <template v-else>
        <div v-if="!channels.length" class="mobile-empty-box">{{ loading ? "加载中" : "暂无通道" }}</div>
        <div class="mobile-card-list">
          <div v-for="row in channels" :key="row.channel_id" class="mobile-item-card">
            <div class="mobile-item-head">
              <div class="mobile-item-title">
                <strong translate="no">{{ row.name }}</strong>
                <el-tag v-if="row.scope === 'global'" size="small" type="warning" effect="light">全局</el-tag>
              </div>
              <el-switch :model-value="row.enabled" size="small" :loading="togglingId === row.channel_id" aria-label="启用" @change="(val: any) => toggleEnabled(row, Boolean(val))" />
            </div>
            <div class="cell-sub">
              <el-tag size="small" effect="plain" :type="channelTypeTag(row.channel_type)">{{ channelTypeLabel(row.channel_type) }}</el-tag>
              <span v-if="!isUserMode" translate="no">{{ row.owner_username }}</span>
              <span v-if="row.quiet_hours_enabled">{{ `免打扰 ${formatHour(row.quiet_start_hour)}–${formatHour(row.quiet_end_hour)}` }}</span>
            </div>
            <div class="mobile-item-sub mono-text">{{ summarizeChannelTarget(row) }}</div>
            <div class="mobile-events"><ChannelEvents :events="channelEvents(row)" /></div>
            <div class="mobile-item-actions">
              <el-button size="small" :loading="testingId === row.channel_id" @click="sendTest(row)">测试</el-button>
              <el-button size="small" type="primary" plain @click="openEdit(row)">编辑</el-button>
              <el-button size="small" type="danger" plain @click="removeChannel(row)">删除</el-button>
            </div>
          </div>
        </div>
      </template>
    </el-card>

    <el-card v-else-if="activeTab === 'deliveries'" class="table-card">
      <div class="table-toolbar">
        <el-select v-model="deliveryChannelFilter" clearable placeholder="全部通道" class="channel-filter" @change="loadDeliveries">
          <el-option v-for="ch in channels" :key="ch.channel_id" :label="isUserMode ? ch.name : `${ch.name} (${ch.owner_username})`" :value="ch.channel_id" />
        </el-select>
        <span class="muted">{{ `最近 ${deliveries.length} 条` }}</span>
      </div>
      <el-table v-if="!isMobile" v-loading="deliveriesLoading && !deliveries.length" :data="deliveriesPager.rows" row-key="delivery_id" empty-text="暂无投递记录">
        <el-table-column label="时间" width="166">
          <template #default="{ row }"><span class="number-text">{{ fmtTime(row.created_at) }}</span></template>
        </el-table-column>
        <el-table-column label="通道" min-width="196">
          <template #default="{ row }">
            <div class="cell-main"><strong translate="no">{{ row.channel_name }}</strong></div>
            <div class="muted">{{ channelTypeLabel(row.channel_type) }}<span v-if="!isUserMode" translate="no">{{ ` · ${row.owner_username}` }}</span></div>
          </template>
        </el-table-column>
        <el-table-column label="消息" min-width="270">
          <template #default="{ row }">
            <div class="delivery-title" :title="row.title">{{ row.title }}</div>
            <div class="cell-sub">
              <el-tag size="small" effect="light" :type="priorityTagType(row.priority)">{{ priorityShortLabel(row.priority) }}</el-tag>
              <span>{{ eventLabel(row.event_type) }}</span>
            </div>
          </template>
        </el-table-column>
        <el-table-column label="状态" width="92">
          <template #default="{ row }"><el-tag round size="small" effect="light" :type="deliveryStatusTag(row.status)">{{ deliveryStatusLabel(row.status) }}</el-tag></template>
        </el-table-column>
        <el-table-column label="结果" min-width="210">
          <template #default="{ row }">
            <div class="delivery-facts">
              <span v-if="row.http_status">{{ `HTTP ${row.http_status}` }}</span>
              <span v-if="row.attempts > 1">{{ `发送 ${row.attempts} 次` }}</span>
              <span v-if="!row.http_status && row.attempts <= 1 && !row.last_error">-</span>
            </div>
            <div v-if="row.last_error" class="delivery-reason two-lines" :class="`is-${row.status}`" :title="row.last_error">{{ row.last_error }}</div>
          </template>
        </el-table-column>
      </el-table>

      <template v-else>
        <div v-if="!deliveries.length" class="mobile-empty-box">{{ deliveriesLoading ? "加载中" : "暂无投递记录" }}</div>
        <div class="mobile-card-list">
          <div v-for="row in deliveriesPager.rows" :key="row.delivery_id" class="mobile-item-card">
            <div class="mobile-item-head">
              <strong class="delivery-title">{{ row.title }}</strong>
              <el-tag round size="small" effect="light" :type="deliveryStatusTag(row.status)">{{ deliveryStatusLabel(row.status) }}</el-tag>
            </div>
            <div class="cell-sub">
              <el-tag size="small" effect="light" :type="priorityTagType(row.priority)">{{ priorityShortLabel(row.priority) }}</el-tag>
              <span>{{ eventLabel(row.event_type) }}</span>
            </div>
            <div class="mobile-item-kv">
              <span>{{ fmtTime(row.created_at) }}</span>
              <span translate="no">{{ row.channel_name }}</span>
              <span v-if="row.http_status">{{ `HTTP ${row.http_status}` }}</span>
              <span v-if="row.attempts > 1">{{ `发送 ${row.attempts} 次` }}</span>
            </div>
            <div v-if="row.last_error" class="mobile-item-sub delivery-reason" :class="`is-${row.status}`">{{ row.last_error }}</div>
          </div>
        </div>
      </template>
      <TablePager :pager="deliveriesPager" />
    </el-card>

    <el-dialog v-model="dialogVisible" :title="editingChannel ? '编辑通道' : '新增通道'" width="min(720px, 94vw)" top="4vh" append-to-body destroy-on-close>
      <el-form label-position="top" class="compact-form" @submit.prevent>
        <div class="field-grid">
          <el-form-item required>
            <template #label>通道类型<InfoTip :items="selectedType.tips" :width="320" /></template>
            <el-select v-model="form.channel_type" @change="resetConfigFields">
              <el-option v-for="(type, key) in CHANNEL_TYPES" :key="key" :value="key" :label="type.label" />
            </el-select>
          </el-form-item>
          <el-form-item label="通道名称" required>
            <el-input v-model="form.name" maxlength="120" placeholder="例如：课题组飞书群" />
          </el-form-item>

          <template v-if="form.channel_type === 'telegram'">
            <el-form-item label="Bot Token" class="wide" :required="!savedConfig?.has_bot_token">
              <el-input v-model="form.bot_token" type="password" show-password autocomplete="off" :placeholder="secretPlaceholder(savedConfig?.bot_token_mask, '从 @BotFather 获取')" />
            </el-form-item>
            <el-form-item label="Chat ID" required>
              <el-input v-model="form.chat_id" placeholder="例如 -1001234567890" />
            </el-form-item>
            <el-form-item label="话题 ID（可选）">
              <el-input-number v-model="form.message_thread_id" :min="0" :controls="false" />
            </el-form-item>
            <el-form-item label="API 地址（可选）" class="wide">
              <el-input v-model="form.api_base_url" placeholder="https://api.telegram.org" />
            </el-form-item>
          </template>

          <template v-else-if="form.channel_type === 'bark'">
            <el-form-item label="Device Key" :required="!savedConfig?.has_device_key">
              <el-input v-model="form.device_key" type="password" show-password autocomplete="off" :placeholder="secretPlaceholder(savedConfig?.device_key_mask, 'Bark App 首页的设备 Key')" />
            </el-form-item>
            <el-form-item label="服务器地址（可选）">
              <el-input v-model="form.server_url" placeholder="https://api.day.app" />
            </el-form-item>
            <el-form-item label="推送分组（可选）">
              <el-input v-model="form.group" placeholder="Bursar" />
            </el-form-item>
            <el-form-item label="铃声（可选）">
              <el-input v-model="form.sound" placeholder="例如 bell、minuet" />
            </el-form-item>
          </template>

          <template v-else-if="form.channel_type === 'webhook'">
            <el-form-item label="Webhook 地址" class="wide" required>
              <el-input v-model="form.url" placeholder="https://example.com/webhook" />
            </el-form-item>
            <el-form-item class="wide">
              <template #label>签名密钥（可选）<InfoTip :content="WEBHOOK_SECRET_RULE" /></template>
              <el-input v-model="form.secret" type="password" show-password autocomplete="off" :placeholder="secretPlaceholder(savedConfig?.secret_mask, '')" />
            </el-form-item>
            <el-form-item label="请求头（可选）" class="wide">
              <el-input v-model="form.headers_text" type="textarea" :rows="2" placeholder="每行一个，例如 Authorization: Bearer your-token" />
            </el-form-item>
          </template>

          <template v-else-if="robotUrlExample">
            <el-form-item label="机器人 Webhook 地址" class="wide" :required="!savedConfig?.has_webhook_url">
              <el-input v-model="form.webhook_url" type="password" show-password autocomplete="off" :placeholder="secretPlaceholder(savedConfig?.webhook_url_mask, robotUrlExample)" />
            </el-form-item>
            <el-form-item v-if="form.channel_type !== 'wecom'" class="wide" :label="form.channel_type === 'feishu' ? '签名校验密钥（可选）' : '加签密钥（可选）'">
              <el-input
                v-model="form.secret"
                type="password"
                show-password
                autocomplete="off"
                :placeholder="secretPlaceholder(savedConfig?.secret_mask, form.channel_type === 'feishu' ? '安全设置选“签名校验”时填写' : '安全设置选“加签”时填写，SEC 开头')"
              />
            </el-form-item>
          </template>

          <template v-else-if="form.channel_type === 'pushplus'">
            <el-form-item label="PushPlus Token" :required="!savedConfig?.has_token">
              <el-input v-model="form.token" type="password" show-password autocomplete="off" :placeholder="secretPlaceholder(savedConfig?.token_mask, 'pushplus.plus 上的用户 Token')" />
            </el-form-item>
            <el-form-item label="群组编码（可选）">
              <el-input v-model="form.topic" maxlength="100" placeholder="留空只推送给自己" />
            </el-form-item>
          </template>

          <el-form-item v-else-if="form.channel_type === 'serverchan'" label="SendKey" class="wide" :required="!savedConfig?.has_send_key">
            <el-input v-model="form.send_key" type="password" show-password autocomplete="off" :placeholder="secretPlaceholder(savedConfig?.send_key_mask, 'SCT 开头')" />
          </el-form-item>

          <template v-else-if="form.channel_type === 'ntfy'">
            <el-form-item label="主题名" required>
              <el-input v-model="form.topic" maxlength="64" placeholder="1~64 位字母、数字、下划线或连字符" />
            </el-form-item>
            <el-form-item label="服务器地址（可选）">
              <el-input v-model="form.server_url" placeholder="https://ntfy.sh" />
            </el-form-item>
            <el-form-item label="访问令牌（可选）" class="wide">
              <el-input v-model="form.token" type="password" show-password autocomplete="off" :placeholder="secretPlaceholder(savedConfig?.token_mask, '主题需要登录才能发布时填写，tk_ 开头')" />
            </el-form-item>
          </template>
        </div>

        <div class="option-bar">
          <div class="option">
            <span>启用</span>
            <el-switch v-model="form.enabled" aria-label="启用" />
          </div>
          <div v-if="meta?.can_manage_global" class="option">
            <span>范围</span>
            <el-radio-group v-model="form.scope" size="small" aria-label="范围">
              <el-radio-button value="personal">个人</el-radio-button>
              <el-radio-button value="global">全局</el-radio-button>
            </el-radio-group>
          </div>
          <div class="option">
            <span>免打扰<InfoTip :content="quietHint" /></span>
            <el-switch v-model="form.quiet_hours_enabled" aria-label="免打扰" />
            <div v-if="form.quiet_hours_enabled" class="hours">
              <el-select v-model="form.quiet_start_hour" size="small" aria-label="免打扰开始时间">
                <el-option v-for="h in hourOptions" :key="h" :label="formatHour(h)" :value="h" />
              </el-select>
              <span class="muted">–</span>
              <el-select v-model="form.quiet_end_hour" size="small" aria-label="免打扰结束时间">
                <el-option v-for="h in hourOptions" :key="h" :label="formatHour(h)" :value="h" />
              </el-select>
            </div>
          </div>
        </div>

        <div class="event-head">
          <strong>订阅事件<InfoTip :items="PRIORITY_RULES" :width="280" /></strong>
          <span class="muted">{{ `${form.subscribed_events.length} / ${availableEvents.length}` }}</span>
        </div>
        <el-checkbox-group v-model="form.subscribed_events" class="event-grid">
          <div v-for="ev in availableEvents" :key="ev.key" class="event-row">
            <el-tooltip :content="ev.description" placement="top-start" :show-after="250">
              <el-checkbox :value="ev.key">{{ ev.label }}</el-checkbox>
            </el-tooltip>
            <el-select v-model="form.event_priorities[ev.key]" size="small" class="event-priority" :aria-label="`${ev.label} 优先级`" :disabled="!form.subscribed_events.includes(ev.key)">
              <template #prefix><i class="priority-dot" :class="form.event_priorities[ev.key]" /></template>
              <el-option v-for="priority in PRIORITIES" :key="priority" :value="priority" :label="priorityShortLabel(priority)" />
            </el-select>
          </div>
        </el-checkbox-group>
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
import { useRoute, useRouter } from "vue-router";
import { ElMessage, ElMessageBox } from "element-plus";
import { Bell, Plus, Refresh } from "@element-plus/icons-vue";
import {
  ApiClient,
  type AdminNotificationChannel,
  type AdminNotificationChannelConfigView,
  type AdminNotificationChannelUpsertPayload,
  type AdminNotificationDelivery,
  type AdminNotificationsMeta,
  type EmailFallbackMinPriority,
  type NotificationChannelType,
  type NotificationPriority,
  type UserNotificationPreferencesResp,
  type UserNotificationPreferencesUpdate,
} from "../../lib/api";
import { settingsState } from "../../lib/settingsStore";
import { authState } from "../../lib/authStore";
import { hasPersonalInbox, refreshInbox } from "../../lib/inboxStore";
import { deviceState } from "../../lib/device";
import { priorityShortLabel, priorityTagType } from "../../lib/notificationPriority";
import { useClientPager } from "../../lib/pager";
import { formatServerDateTime } from "../../lib/time";
import { pickText } from "../../lib/uiLocale";
import GlassTabs, { type GlassTabItem } from "../../components/GlassTabs.vue";
import InfoTip from "../../components/InfoTip.vue";
import TablePager from "../../components/TablePager.vue";
import ChannelEvents, { type ChannelEvent } from "./notifications/ChannelEvents.vue";
import NotificationEmailPanel from "./user/NotificationEmailPanel.vue";
import WebPushPanel from "./user/WebPushPanel.vue";

type NotifyTab = "personal" | "channels" | "deliveries";

const route = useRoute();
const router = useRouter();
const isMobile = computed(() => deviceState.isMobile);
const isUserMode = computed(() => route.path.startsWith("/user/"));

const loading = ref(false);
const deliveriesLoading = ref(false);
const saving = ref(false);
const savingThreshold = ref(false);
const savingEmailFallback = ref(false);
const testingId = ref<number | null>(null);
const togglingId = ref<number | null>(null);
const error = ref("");

const meta = ref<AdminNotificationsMeta | null>(null);
const channels = ref<AdminNotificationChannel[]>([]);
const deliveries = ref<AdminNotificationDelivery[]>([]);
const deliveriesPager = useClientPager(() => deliveries.value);
const deliveryChannelFilter = ref<number | undefined>(undefined);
const pointsLowThreshold = ref(100);
const thresholdChanged = computed(() => Number(pointsLowThreshold.value || 0) !== Number(meta.value?.preferences?.points_low_threshold ?? 0));

const hasPersonalTab = computed(() => isUserMode.value && hasPersonalInbox.value);
const tabs = computed<GlassTabItem<NotifyTab>[]>(() => {
  const limit = meta.value?.max_channels;
  return [
    ...(hasPersonalTab.value ? [{ key: "personal" as const, label: "邮箱与浏览器" }] : []),
    { key: "channels", label: pickText("通知通道", "Channels"), count: meta.value ? (limit ? `${channels.value.length} / ${limit}` : channels.value.length) : null },
    { key: "deliveries", label: "投递记录" },
  ];
});
const activeTab = ref<NotifyTab>(tabFromQuery(route.query.tab));

function tabFromQuery(value: unknown): NotifyTab {
  const text = String(Array.isArray(value) ? value[0] : value || "");
  return (tabs.value.find((tab) => tab.key === text) ?? tabs.value[0]).key;
}

const dialogVisible = ref(false);
const editingChannel = ref<AdminNotificationChannel | null>(null);

const hourOptions = Array.from({ length: 24 }, (_, i) => i);

// What a low-priority notification does on the platform; quiet hours lower the priority.
type QuietBehaviour = "silent" | "passed-on" | "none";

const CHANNEL_TYPES: Record<NotificationChannelType, { label: string; tag: "primary" | "success" | "warning" | "info"; quiet: QuietBehaviour; tips: string[] }> = {
  wecom: {
    label: "企业微信群机器人",
    tag: "success",
    quiet: "none",
    tips: ["群设置 → 消息推送（旧版叫“群机器人”）→ 添加，复制 Webhook 地址。"],
  },
  feishu: {
    label: "飞书群机器人",
    tag: "primary",
    quiet: "none",
    tips: [
      "群设置 → 群机器人 → 添加机器人 → 自定义机器人，复制 Webhook 地址。",
      "安全设置可选“签名校验”并在下面填写密钥，或选“自定义关键词”并填 Bursar。",
    ],
  },
  dingtalk: {
    label: "钉钉群机器人",
    tag: "primary",
    quiet: "none",
    tips: [
      "群设置 → 机器人 → 添加机器人 → 自定义，复制 Webhook 地址。",
      "安全设置可选“加签”并在下面填写密钥，或选“自定义关键词”并填 Bursar。",
    ],
  },
  pushplus: {
    label: "PushPlus（微信）",
    tag: "success",
    quiet: "none",
    tips: ["用微信登录 pushplus.plus 后复制 Token。PushPlus 要求账号先完成实名认证，否则不发送。"],
  },
  serverchan: {
    label: "Server酱（微信）",
    tag: "success",
    quiet: "none",
    tips: ["用微信登录 sct.ftqq.com 后复制 SendKey。免费账号每天最多 5 条。"],
  },
  telegram: {
    label: "Telegram Bot",
    tag: "primary",
    quiet: "silent",
    tips: ["向 @BotFather 发送 /newbot 得到 Token。先给机器人发一条消息或把它拉进群，它才能发给你。"],
  },
  bark: {
    label: "Bark (iOS)",
    tag: "success",
    quiet: "silent",
    tips: ["Bark App 首页的推送地址里，域名后面的那一段就是 Device Key。"],
  },
  ntfy: {
    label: "ntfy",
    tag: "info",
    quiet: "silent",
    tips: [
      "在 ntfy App 或网页中订阅同一个主题即可收到。",
      "公共服务器上知道主题名的人都能读到消息，请用不易猜到的名称。",
    ],
  },
  webhook: {
    label: "通用 Webhook",
    tag: "warning",
    quiet: "passed-on",
    tips: ["以 JSON 格式 POST 到该地址，字段为 event_type、priority、title、body、link_path、timestamp 与 data。"],
  },
};

const QUIET_HINTS: Record<QuietBehaviour, string> = {
  silent: "免打扰时段内（北京时间），除「紧急」外的通知静音送达。",
  "passed-on": "免打扰时段内（北京时间），除「紧急」外的通知改以低优先级（priority=low）发送。",
  none: "该平台没有静音送达，免打扰时段内的通知仍会正常提醒。",
};

const ROBOT_URL_EXAMPLES: Partial<Record<NotificationChannelType, string>> = {
  wecom: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=…",
  feishu: "https://open.feishu.cn/open-apis/bot/v2/hook/…",
  dingtalk: "https://oapi.dingtalk.com/robot/send?access_token=…",
};

const DEFAULT_SERVER_URLS: Partial<Record<NotificationChannelType, string>> = {
  bark: "https://api.day.app",
  ntfy: "https://ntfy.sh",
};

const PRIORITIES: NotificationPriority[] = ["low", "normal", "high", "critical"];
const PRIORITY_RULES = ["低：Telegram、Bark、ntfy 静音送达。", "高：Bark 以时效性通知送达。", "紧急：不受免打扰时段影响。"];
const WEBHOOK_SECRET_RULE = "填写后每个请求带 X-Bursar-Signature: sha256=…，为正文的 HMAC-SHA256 签名。";
const THRESHOLD_RULE =
  "当通用+结转+充值余额从该阈值以上降到该值（含）以下时通知一次；余额恢复高于阈值后自动重新布防。填 0 关闭。";
const EMAIL_FALLBACK_RULES = [
  "某条通知没有任何通道或浏览器可以送达，或全部发送失败时，改发邮件。",
  "优先发到已验证的常用通知邮箱；没有绑定时发到注册邮箱。",
  "短时间内的多条通知合并为一封，每 24 小时最多 10 封；已在站内读过的不再发。",
  "平台公告不发邮件。站内个人消息始终保留，不受这里影响。",
];

// Secrets come back masked, so their inputs start empty; one left empty keeps the saved value.
function configFields(type: NotificationChannelType, config?: AdminNotificationChannelConfigView | null) {
  return {
    bot_token: "",
    chat_id: config?.chat_id || "",
    message_thread_id: Number(config?.message_thread_id || 0),
    api_base_url: config?.api_base_url || "",
    server_url: config?.server_url || DEFAULT_SERVER_URLS[type] || "",
    device_key: "",
    group: config?.group || "Bursar",
    sound: config?.sound || "",
    url: config?.url || "",
    secret: "",
    headers_text: formatHeadersText(config?.headers),
    webhook_url: "",
    token: "",
    topic: config?.topic || "",
    send_key: "",
  };
}

const form = ref({
  name: "",
  channel_type: "wecom" as NotificationChannelType,
  scope: "personal" as "global" | "personal",
  enabled: true,
  subscribed_events: [] as string[],
  event_priorities: {} as Record<string, NotificationPriority>,
  quiet_hours_enabled: false,
  quiet_start_hour: 23,
  quiet_end_hour: 8,
  ...configFields("wecom"),
});

const selectedType = computed(() => CHANNEL_TYPES[form.value.channel_type]);
const quietHint = computed(() => QUIET_HINTS[selectedType.value.quiet]);
// Empty for types that are not group robots.
const robotUrlExample = computed(() => ROBOT_URL_EXAMPLES[form.value.channel_type] ?? "");

const availableEvents = computed(() => meta.value?.events ?? []);

const pageRules = computed(() => {
  if (isUserMode.value) {
    return ["每个事件可单独设定优先级，并支持夜间免打扰。", "没有通道或浏览器能送达时，按「邮件兜底」改发邮件。", "站内个人消息始终保留。"];
  }
  if (meta.value?.can_manage_global) {
    return ["每个事件可单独设定优先级，并支持夜间免打扰。", "发送前会校验通道所有者的权限，撤权后自动停发。"];
  }
  return ["每个事件可单独设定优先级，并支持夜间免打扰。", "只能订阅当前账号有权限处理的事件。"];
});

const canAddChannel = computed(() => {
  const m = meta.value;
  return !!m && m.events.length > 0 && !(m.max_channels > 0 && channels.value.length >= m.max_channels);
});

// The saved config of the channel being edited. Null for a new channel, and after
// switching to another type, where the saved secrets do not apply.
const savedConfig = computed(() => {
  const ch = editingChannel.value;
  return ch && ch.channel_type === form.value.channel_type ? ch.config : null;
});

function secretPlaceholder(mask: string | undefined, fallback: string): string {
  return mask ? `已保存（${mask}），留空表示不修改` : fallback;
}

const emailFallbackOn = computed(() => {
  const prefs = meta.value?.preferences;
  return !!prefs?.email_fallback_enabled && prefs.email_fallback_min_priority !== "off";
});

const emailFallbackProblem = computed(() => {
  const status = meta.value?.email_fallback;
  if (!status?.email) return "账号没有邮箱，不会发送";
  return status.smtp_configured ? "" : "平台未配置发信服务，不会发送";
});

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
  return CHANNEL_TYPES[t as NotificationChannelType]?.label ?? t;
}

function channelTypeTag(t: string): "primary" | "success" | "warning" | "info" {
  return CHANNEL_TYPES[t as NotificationChannelType]?.tag ?? "info";
}

function defaultEventPriority(key: string): NotificationPriority {
  const hit = availableEvents.value.find((e) => e.key === key);
  if (hit?.default_priority) return hit.default_priority;
  if (key === "node.alert" || key === "security.alert" || key === "user.announcement.published") return "low";
  if (key === "holiday.summary") return "normal";
  if (key === "disk.usage.alert" || key === "gpu.idle.escalated" || key === "user.gpu.idle_reminder" || key === "user.gpu.available" || key === "user.points.budget_alert") return "normal";
  if (key === "user.process.killed") return "critical";
  return "high";
}

function channelEventPriority(row: AdminNotificationChannel, ev: string): NotificationPriority {
  return row.event_priorities?.[ev] || defaultEventPriority(ev);
}

// Most urgent first.
function channelEvents(row: AdminNotificationChannel): ChannelEvent[] {
  return (row.subscribed_events ?? [])
    .map((key) => ({ key, label: eventLabel(key), priority: channelEventPriority(row, key) }))
    .sort((a, b) => PRIORITIES.indexOf(b.priority) - PRIORITIES.indexOf(a.priority));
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
    "holiday.summary": "节假日活动总结",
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
  if (row.channel_type === "ntfy") {
    return `${row.config.server_url || "https://ntfy.sh"}/${row.config.topic || "-"}`;
  }
  if (row.channel_type === "pushplus") {
    return [`token=${row.config.token_mask || "****"}`, row.config.topic && `topic=${row.config.topic}`].filter(Boolean).join(" · ");
  }
  if (row.channel_type === "serverchan") {
    return `sendkey=${row.config.send_key_mask || "****"}`;
  }
  return row.config.webhook_url_mask || row.config.url || "-";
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
    channel_type: "wecom",
    scope: "personal",
    enabled: true,
    subscribed_events: availableEvents.value.map((e) => e.key),
    event_priorities: buildDefaultPrioritiesMap(),
    quiet_hours_enabled: true,
    quiet_start_hour: 23,
    quiet_end_hour: 8,
    ...configFields("wecom"),
  };
}

// Fields such as the token are shared by several types; values typed for one do not carry over.
function resetConfigFields() {
  Object.assign(form.value, configFields(form.value.channel_type, savedConfig.value));
}

function openCreate() {
  activeTab.value = "channels";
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
    ...configFields(row.channel_type, row.config),
  };
  dialogVisible.value = true;
}

function configPayload(): AdminNotificationChannelUpsertPayload["config"] {
  const f = form.value;
  const secret = (value: string) => value.trim() || undefined;
  switch (f.channel_type) {
    case "telegram":
      return {
        bot_token: secret(f.bot_token),
        chat_id: f.chat_id.trim(),
        message_thread_id: Number(f.message_thread_id || 0),
        api_base_url: f.api_base_url.trim() || undefined,
      };
    case "bark":
      return {
        server_url: f.server_url.trim() || undefined,
        device_key: secret(f.device_key),
        group: f.group.trim() || undefined,
        sound: f.sound.trim() || undefined,
      };
    case "webhook":
      return { url: f.url.trim(), secret: secret(f.secret), headers: parseHeadersText(f.headers_text) };
    case "wecom":
      return { webhook_url: secret(f.webhook_url) };
    case "feishu":
    case "dingtalk":
      return { webhook_url: secret(f.webhook_url), secret: secret(f.secret) };
    case "pushplus":
      return { token: secret(f.token), topic: f.topic.trim() };
    case "serverchan":
      return { send_key: secret(f.send_key) };
    case "ntfy":
      return { server_url: f.server_url.trim() || undefined, topic: f.topic.trim(), token: secret(f.token) };
  }
}

function buildPayload(): AdminNotificationChannelUpsertPayload {
  const f = form.value;
  const eventPriorities: Record<string, NotificationPriority> = {};
  for (const ev of f.subscribed_events) {
    eventPriorities[ev] = f.event_priorities[ev] || defaultEventPriority(ev);
  }
  return {
    name: f.name.trim(),
    channel_type: f.channel_type,
    scope: meta.value?.can_manage_global ? f.scope : "personal",
    enabled: f.enabled,
    subscribed_events: f.subscribed_events,
    event_priorities: eventPriorities,
    quiet_hours_enabled: f.quiet_hours_enabled,
    quiet_start_hour: f.quiet_start_hour,
    quiet_end_hour: f.quiet_end_hour,
    config: configPayload(),
  };
}

function applyPreferences(res: UserNotificationPreferencesResp) {
  if (!meta.value) return;
  meta.value.preferences = res.preferences;
  meta.value.email_fallback = res.email_fallback;
  meta.value.notification_sender_email = res.notification_sender_email;
}

async function updatePreferences(update: UserNotificationPreferencesUpdate) {
  applyPreferences(await client().userSetNotificationPreferences(update));
}

function onNotificationEmailChange(res: UserNotificationPreferencesResp) {
  applyPreferences(res);
  refreshReach();
}

async function saveThreshold() {
  savingThreshold.value = true;
  try {
    await updatePreferences({ points_low_threshold: Number(pointsLowThreshold.value || 0) });
    ElMessage.success("预警阈值已保存");
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    savingThreshold.value = false;
  }
}

async function setEmailFallback(enabled: boolean, minPriority?: EmailFallbackMinPriority) {
  savingEmailFallback.value = true;
  try {
    // "off" can also be stored as the level; switching on then needs a real one.
    const level = minPriority ?? (enabled && meta.value?.preferences?.email_fallback_min_priority === "off" ? "high" : undefined);
    await updatePreferences({ email_fallback_enabled: enabled, ...(level ? { email_fallback_min_priority: level } : {}) });
    refreshReach();
    ElMessage.success(enabled ? "邮件兜底设置已保存" : "已关闭邮件兜底");
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    savingEmailFallback.value = false;
  }
}

// The hints elsewhere depend on whether a channel, a bound email or the email fallback reaches the user.
function refreshReach() {
  if (isUserMode.value) refreshInbox().catch(() => {});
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
    refreshReach();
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
        topic: row.config.topic,
      },
    };
    if (isUserMode.value) {
      await client().userUpdateNotificationChannel(row.channel_id, payload);
    } else {
      await client().adminUpdateNotificationChannel(row.channel_id, payload);
    }
    row.enabled = enabled;
    refreshReach();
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
    refreshReach();
    await reloadAll();
  } catch {
    // cancelled
  }
}

async function loadDeliveries() {
  deliveriesLoading.value = true;
  try {
    const res = isUserMode.value
      ? await client().userNotificationDeliveries({ channel_id: deliveryChannelFilter.value, limit: 200 })
      : await client().adminNotificationDeliveries({ channel_id: deliveryChannelFilter.value, limit: 200 });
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
    if (activeTab.value === "deliveries") await loadDeliveries();
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    loading.value = false;
  }
}

watch(activeTab, (tab) => {
  if (tab === "deliveries") void loadDeliveries();
  if (tabFromQuery(route.query.tab) === tab) return;
  const query = { ...route.query };
  if (tab === tabs.value[0].key) delete query.tab;
  else query.tab = tab;
  void router.replace({ query });
});

watch(
  () => route.query.tab,
  (value) => {
    activeTab.value = tabFromQuery(value);
  },
);

watch(isUserMode, () => {
  deliveryChannelFilter.value = undefined;
  void reloadAll();
});

void reloadAll();
</script>

<style scoped src="./notifications/compactForm.css"></style>
<style scoped>
.notify-page { display: flex; flex-direction: column; gap: 16px; min-width: 0; }
.muted { color: #94a3b8; font-size: 12.5px; }
.number-text { font-variant-numeric: tabular-nums; }
.mono-text { color: #475569; font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace; font-size: 12px; overflow-wrap: anywhere; }
.ops-hero-actions .el-button--primary.is-disabled { opacity: .5; }

.personal-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; }
.rules-card { grid-column: 1 / -1; }
.rules-card :deep(.el-card__body) { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 12px 40px; padding: 13px 18px; }
.rule { display: flex; align-items: center; gap: 8px 12px; flex-wrap: wrap; min-height: 36px; }
.rule-label { display: inline-flex; align-items: center; color: #334155; font-weight: 600; }
.rule .el-input-number { width: 148px; min-width: 0; }
.rule-level { width: 168px; }
.rule-problem { color: #b45309; font-size: 12.5px; }

.table-toolbar { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 14px; }
.channel-filter { width: 260px; }
.two-lines { display: -webkit-box; overflow: hidden; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
.cell-main { display: flex; align-items: center; gap: 2px 6px; flex-wrap: wrap; }
.cell-main strong { min-width: 0; color: #0f172a; font-weight: 650; overflow-wrap: anywhere; }
.cell-sub { display: flex; align-items: center; gap: 4px 8px; flex-wrap: wrap; margin-top: 4px; color: #64748b; font-size: 12px; }
.row-actions { display: flex; align-items: center; gap: 8px; }
.row-actions .el-button + .el-button { margin-left: 0; }
.delivery-title { overflow: hidden; color: #0f172a; font-weight: 600; text-overflow: ellipsis; white-space: nowrap; }
.delivery-facts { color: #64748b; font-size: 12.5px; font-variant-numeric: tabular-nums; }
.delivery-facts > span + span::before { content: "·"; margin: 0 5px; }
.delivery-reason { color: #64748b; font-size: 12px; line-height: 1.45; overflow-wrap: anywhere; }
.delivery-reason.is-failed { color: #b91c1c; }
.delivery-reason.is-pending { color: #b45309; }

.option-bar {
  display: flex;
  align-items: center;
  gap: 8px 28px;
  flex-wrap: wrap;
  min-height: 48px;
  margin: 16px 0;
  padding: 6px 14px;
  border: 1px solid rgba(203, 213, 225, .6);
  border-radius: 11px;
  background: rgba(248, 250, 252, .6);
}
.option { display: inline-flex; align-items: center; gap: 8px; }
.option > span:first-child { display: inline-flex; align-items: center; color: #475569; font-weight: 600; }
.hours { display: inline-flex; align-items: center; gap: 8px; }
.hours .el-select { width: 88px; }
.event-head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 8px; }
.event-head strong { display: inline-flex; align-items: center; color: #475569; font-size: 14px; font-weight: 600; }
.event-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 0 28px; font-size: 14px; line-height: 1.5; }
.event-row { display: flex; align-items: center; justify-content: space-between; gap: 10px; min-height: 37px; border-bottom: 1px solid rgba(226, 232, 240, .8); }
.event-row :deep(.el-checkbox) { min-width: 0; margin-right: 0; font-weight: 500; }
.event-row :deep(.el-checkbox__label) { overflow: hidden; color: #94a3b8; line-height: 1.5; text-overflow: ellipsis; }
.event-row :deep(.el-checkbox.is-checked .el-checkbox__label) { color: #1e293b; }
.event-priority { flex: none; width: 92px; }
.priority-dot { width: 7px; height: 7px; border-radius: 50%; background: #3b82f6; }
.priority-dot.low { background: #94a3b8; }
.priority-dot.high { background: #f59e0b; }
.priority-dot.critical { background: #ef4444; }

html.is-mobile-ui .personal-grid,
html.is-mobile-ui .rules-card :deep(.el-card__body),
html.is-mobile-ui .event-grid { grid-template-columns: minmax(0, 1fr); }
html.is-mobile-ui .personal-grid { gap: 12px; }
html.is-mobile-ui .rule:first-child .rule-label { flex: 0 0 100%; }
html.is-mobile-ui .rule .el-input-number { flex: 1 1 0; width: auto !important; }
html.is-mobile-ui .rule-level { flex: 1 1 168px; width: auto; }
html.is-mobile-ui .option { flex-wrap: wrap; width: 100%; }
html.is-mobile-ui .option > :nth-child(2),
html.is-mobile-ui .hours { margin-left: auto; }
html.is-mobile-ui .event-row { min-height: 44px; }
html.is-mobile-ui .table-toolbar { margin-bottom: 10px; }
html.is-mobile-ui .channel-filter { flex: 1 1 auto; width: auto; }
html.is-mobile-ui .mobile-events { margin-top: 8px; }
html.is-mobile-ui .mobile-item-head .el-tag { flex: none; }
html.is-mobile-ui .delivery-title { white-space: normal; overflow-wrap: anywhere; }
</style>
