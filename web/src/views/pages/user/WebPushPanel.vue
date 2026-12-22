<template>
  <el-card class="reach-card">
    <template #header>
      <div class="reach-head">
        <strong><el-icon><Monitor /></el-icon>浏览器推送<InfoTip :items="RULES" :width="340" /></strong>
        <el-tag v-if="data || support !== 'ok'" round effect="light" :type="device.tag">{{ device.text }}</el-tag>
      </div>
    </template>

    <div class="reach-row">
      <div class="reach-name">
        <strong>{{ describeUserAgent(userAgent) }}</strong>
        <span v-if="device.note" class="reach-warn">{{ device.note }}</span>
        <span v-else>{{ current ? stateText(current) : "当前浏览器" }}</span>
      </div>
      <div class="reach-actions">
        <el-button v-if="current" size="small" :loading="removingId === current.id" @click="remove(current)">关闭</el-button>
        <el-button v-else size="small" type="primary" :loading="enabling" :disabled="!data || support !== 'ok'" @click="enable">在此浏览器开启</el-button>
      </div>
    </div>
    <div v-for="s in others" :key="s.id" class="reach-row">
      <div class="reach-name">
        <strong :title="s.user_agent">{{ describeUserAgent(s.user_agent) }}<el-tag v-if="!s.enabled" size="small" type="danger" effect="light">已失效</el-tag></strong>
        <span v-if="s.last_error" class="reach-warn">{{ s.last_error }}</span>
        <span v-else>{{ stateText(s) }}</span>
      </div>
      <div class="reach-actions">
        <el-button size="small" :loading="removingId === s.id" @click="remove(s)">移除</el-button>
      </div>
    </div>

    <div class="reach-foot">
      <span v-if="error" class="reach-warn">{{ error }}</span>
      <span v-else-if="data">{{ `已登记的浏览器 ${data.subscriptions.length} / ${data.max_subscriptions}` }}</span>
      <el-button size="small" :loading="testing" :disabled="!activeCount" @click="sendTest">测试</el-button>
    </div>
  </el-card>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { ElMessage } from "element-plus";
import { Monitor } from "@element-plus/icons-vue";
import { ApiClient, type UserWebPushSubscription } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { refreshInbox } from "../../../lib/inboxStore";
import { settingsState } from "../../../lib/settingsStore";
import { formatServerDateTime } from "../../../lib/time";
import { currentEndpointHash, describeUserAgent, disableWebPush, enableWebPush, webPushSupport, type WebPushSupport } from "../../../lib/webPush";
import InfoTip from "../../../components/InfoTip.vue";

const RULES = [
  "有新的个人消息时由浏览器弹出系统通知，不需要停留在本站页面；浏览器完全退出后通常收不到。",
  "平台公告不推送。除紧急消息外，23:00 至次日 8:00 的通知静音显示。",
  "每个浏览器需要单独开启。退出登录后仍会收到，公用电脑请先关闭。",
];

const UNAVAILABLE: Record<Exclude<WebPushSupport, "ok">, string> = {
  insecure: "请改用 https:// 地址打开本站",
  "ios-tab": "iPhone 和 iPad 的标签页不支持，可改用 Bark 通道",
  unsupported: "请使用新版 Edge、Chrome、Firefox 或 Safari",
};

const support = webPushSupport();
const userAgent = navigator.userAgent;
const data = ref<{ subscriptions: UserWebPushSubscription[]; max_subscriptions: number } | null>(null);
const endpointHash = ref("");
const blocked = ref(false);
const error = ref("");
const enabling = ref(false);
const testing = ref(false);
const removingId = ref(0);

const recorded = computed(() => data.value?.subscriptions.find((s) => s.endpoint_hash === endpointHash.value) ?? null);
const current = computed(() => (recorded.value?.enabled ? recorded.value : null));
// Every registered browser except this one when it is on; a rejected one stays listed.
const others = computed(() => (data.value?.subscriptions ?? []).filter((s) => s.id !== current.value?.id));
const activeCount = computed(() => (data.value?.subscriptions ?? []).filter((s) => s.enabled).length);

const device = computed<{ text: string; tag: "success" | "info" | "warning"; note?: string }>(() => {
  if (support !== "ok") return { text: "不可用", tag: "warning", note: UNAVAILABLE[support] };
  if (blocked.value) return { text: "已禁止", tag: "warning", note: "请在浏览器的网站设置中允许本站通知" };
  return current.value ? { text: "已开启", tag: "success" } : { text: "未开启", tag: "info" };
});

function stateText(s: UserWebPushSubscription): string {
  return s.last_success_at ? `最近送达 ${formatServerDateTime(s.last_success_at)}` : `登记于 ${formatServerDateTime(s.created_at)}`;
}

const client = () => new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });

async function load(): Promise<void> {
  if (support === "ok") {
    blocked.value = Notification.permission === "denied";
    endpointHash.value = await currentEndpointHash().catch(() => "");
  }
  try {
    data.value = await client().userWebPushSubscriptions();
    error.value = "";
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  }
}

// The hints elsewhere depend on whether any browser is subscribed.
async function reload(): Promise<void> {
  refreshInbox().catch(() => {});
  await load();
}

async function enable(): Promise<void> {
  enabling.value = true;
  try {
    // recorded but not enabled: the push service has rejected this subscription.
    await enableWebPush(client(), Boolean(recorded.value));
    ElMessage.success("已在此浏览器开启通知");
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  }
  await reload();
  enabling.value = false;
}

async function remove(s: UserWebPushSubscription): Promise<void> {
  removingId.value = s.id;
  try {
    if (s.endpoint_hash === endpointHash.value) await disableWebPush(client(), s.id);
    else await client().userDeleteWebPushSubscription(s.id);
    ElMessage.success("已移除，该浏览器不再收到通知");
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  }
  await reload();
  removingId.value = 0;
}

async function sendTest(): Promise<void> {
  testing.value = true;
  try {
    const { sent, results } = await client().userTestWebPush();
    const failed = results.length - sent;
    if (failed) ElMessage.warning(`已发送到 ${sent} 个浏览器，另有 ${failed} 个失败`);
    else ElMessage.success(`已发送到 ${sent} 个浏览器`);
  } catch (e: any) {
    ElMessage.error(`测试发送失败：${e?.message ?? String(e)}`);
  }
  await load();
  testing.value = false;
}

onMounted(() => {
  void load();
});
</script>

<style scoped src="./reachCard.css"></style>
