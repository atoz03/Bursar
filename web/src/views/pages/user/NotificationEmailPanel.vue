<template>
  <el-card class="reach-card">
    <template #header>
      <div class="reach-head">
        <strong><el-icon><Message /></el-icon>常用通知邮箱<InfoTip :items="RULES" :width="340" /></strong>
        <el-tag round effect="light" :type="email ? 'success' : 'warning'">{{ email ? "已绑定" : "未绑定" }}</el-tag>
      </div>
    </template>

    <div v-if="email" class="reach-row">
      <div class="reach-name">
        <strong translate="no" :title="email">{{ email }}</strong>
        <span v-if="senderEmail && fallbackOff" class="reach-warn">邮件兜底已关闭，只发积分余额预警</span>
        <span v-else>{{ `绑定于 ${formatServerDateTime(preferences.notification_email_verified_at || "")}` }}</span>
      </div>
      <div class="reach-actions">
        <el-button size="small" @click="changing = !changing">{{ changing ? "取消更换" : "更换" }}</el-button>
        <el-button size="small" :loading="removing" @click="unbind">解绑</el-button>
      </div>
    </div>

    <!-- Two forms on one grid: Enter submits the field it was typed in. -->
    <div v-if="!email || changing" class="bind-grid">
      <form @submit.prevent="sendCode">
        <el-input
          v-model="address"
          type="email"
          autocomplete="email"
          maxlength="254"
          aria-label="常用通知邮箱"
          placeholder="QQ、163、Gmail 等，不限校内邮箱"
          :disabled="sending || !senderEmail"
        />
        <el-button type="primary" plain native-type="submit" :loading="sending" :disabled="!address.trim() || resendIn > 0 || !senderEmail">{{ sendLabel }}</el-button>
      </form>
      <form @submit.prevent="verify">
        <el-input
          ref="codeInput"
          :model-value="code"
          inputmode="numeric"
          autocomplete="one-time-code"
          aria-label="6 位验证码"
          placeholder="6 位验证码"
          :disabled="!senderEmail"
          @update:model-value="(v: string) => (code = v.replace(/\D/g, '').slice(0, 6))"
        />
        <el-button type="primary" native-type="submit" :loading="verifying" :disabled="!address.trim() || code.length < 6">验证并绑定</el-button>
      </form>
      <div v-if="sentTo" class="bind-sent" role="status">{{ `已发到 ${sentTo}，10 分钟内有效` }}</div>
    </div>

    <div class="reach-foot">
      <template v-if="senderEmail">
        <span>发件地址</span>
        <button type="button" class="sender-chip" title="点击复制" @click="copySender">
          <span translate="no">{{ senderEmail }}</span>
          <el-icon><CopyDocument /></el-icon>
        </button>
        <InfoTip :items="SENDER_RULES" :width="280" />
      </template>
      <span v-else class="reach-warn">{{ email ? "平台未配置发信服务，不会发送" : "平台未配置发信服务，暂时不能绑定" }}</span>
      <el-button v-if="email" size="small" :loading="testing" :disabled="!senderEmail" @click="sendTest">测试</el-button>
    </div>
  </el-card>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref } from "vue";
import { ElMessage, ElMessageBox, type InputInstance } from "element-plus";
import { CopyDocument, Message } from "@element-plus/icons-vue";
import { ApiClient, type UserNotificationPreferences, type UserNotificationPreferencesResp } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { writeClipboardText } from "../../../lib/clipboard";
import { settingsState } from "../../../lib/settingsStore";
import { formatServerDateTime } from "../../../lib/time";
import InfoTip from "../../../components/InfoTip.vue";

const RULES = [
  "没有通道或浏览器能送达时，个人消息改发到这个邮箱，最低优先级在下方「邮件兜底」设置；积分余额预警直接发到这里。",
  "首次绑定后默认接收「普通及以上」，即全部个人提醒；已关闭邮件兜底或设为「仅紧急」的保持不变。",
  "注册邮箱不变，仍用于找回密码和开户。解绑后，通知邮件改发到注册邮箱。",
  "验证码 10 分钟内有效，最多输错 5 次；每 60 秒可以发送一次，每小时最多 5 次。",
];
const SENDER_RULES = ["请加入白名单或通讯录，避免紧急提醒进入垃圾箱。"];
// Between two codes; the server enforces it and the hourly limit.
const RESEND_SECONDS = 60;

const props = defineProps<{
  preferences: UserNotificationPreferences;
  // The From address of notification mail; empty when the platform cannot send any.
  senderEmail: string;
  // The user switched the email fallback off.
  fallbackOff: boolean;
}>();
const emit = defineEmits<{ (e: "change", resp: UserNotificationPreferencesResp): void }>();

const address = ref("");
const code = ref("");
const codeInput = ref<InputInstance>();
const sentTo = ref("");
const changing = ref(false);
const sending = ref(false);
const verifying = ref(false);
const testing = ref(false);
const removing = ref(false);

const email = computed(() => (props.preferences.notification_email_verified_at ? props.preferences.notification_email : ""));

const resendAt = ref(0);
const now = ref(0);
const resendIn = computed(() => Math.max(0, Math.ceil((resendAt.value - now.value) / 1000)));
const sendLabel = computed(() => {
  if (resendIn.value > RESEND_SECONDS) return `${Math.ceil(resendIn.value / 60)} 分钟后可重发`;
  return resendIn.value ? `${resendIn.value} 秒后可重发` : "发送验证码";
});
let timer = 0;

function tick(): void {
  now.value = Date.now();
  if (now.value >= resendAt.value) window.clearInterval(timer);
}

function startCountdown(seconds: number): void {
  window.clearInterval(timer);
  timer = window.setInterval(tick, 1000);
  resendAt.value = Date.now() + seconds * 1000;
  tick();
}

onBeforeUnmount(() => window.clearInterval(timer));

// Refused and failed sends say how long to wait before the next one.
function retryAfterSeconds(e: any): number {
  try {
    return Number(JSON.parse(e.body).retry_after_seconds) || 0;
  } catch {
    return 0;
  }
}

const client = () => new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });

async function sendCode(): Promise<void> {
  sending.value = true;
  try {
    const resp = await client().userSendNotificationEmailCode(address.value.trim());
    address.value = resp.email;
    sentTo.value = resp.email;
    code.value = "";
    startCountdown(RESEND_SECONDS);
    await nextTick();
    codeInput.value?.focus();
  } catch (e: any) {
    const wait = retryAfterSeconds(e);
    if (wait) startCountdown(wait);
    ElMessage.error(e?.message ?? String(e));
  } finally {
    sending.value = false;
  }
}

function applyChange(resp: UserNotificationPreferencesResp): void {
  address.value = "";
  code.value = "";
  sentTo.value = "";
  changing.value = false;
  emit("change", resp);
}

async function verify(): Promise<void> {
  verifying.value = true;
  try {
    applyChange(await client().userVerifyNotificationEmail(address.value.trim(), code.value));
    ElMessage.success("常用通知邮箱已绑定");
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    verifying.value = false;
  }
}

async function unbind(): Promise<void> {
  try {
    await ElMessageBox.confirm("解绑后，通知邮件改发到注册邮箱。", "解绑常用通知邮箱", {
      type: "warning",
      confirmButtonText: "解绑",
      cancelButtonText: "取消",
    });
  } catch {
    return;
  }
  removing.value = true;
  try {
    applyChange(await client().userDeleteNotificationEmail());
    ElMessage.success("已解绑常用通知邮箱");
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    removing.value = false;
  }
}

async function sendTest(): Promise<void> {
  testing.value = true;
  try {
    const resp = await client().userTestNotificationEmail();
    ElMessage.success(`测试邮件已发到 ${resp.email}，没收到请查看垃圾箱`);
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    testing.value = false;
  }
}

async function copySender(): Promise<void> {
  try {
    await writeClipboardText(props.senderEmail);
    ElMessage.success("已复制");
  } catch {
    ElMessage.error("复制失败，请手动复制");
  }
}
</script>

<style scoped src="./reachCard.css"></style>
<style scoped>
.bind-grid { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 10px 8px; padding: 12px 0 14px; }
.bind-grid form { display: contents; }
.bind-grid :deep(.el-input__inner:placeholder-shown) { text-overflow: ellipsis; }
.bind-grid .el-button { width: 100%; font-variant-numeric: tabular-nums; }
.bind-sent { grid-column: 1 / -1; color: #15803d; font-size: 12.5px; overflow-wrap: anywhere; }
.sender-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  flex: 0 1 auto;
  min-width: 0;
  height: 26px;
  padding: 0 9px;
  border: 1px solid rgba(148, 163, 184, .34);
  border-radius: 999px;
  background: rgba(241, 245, 249, .8);
  color: #334155;
  font: inherit;
  font-weight: 600;
  cursor: pointer;
  transition: border-color .16s ease, color .16s ease, background-color .16s ease;
}
.sender-chip:hover { border-color: rgba(59, 130, 246, .5); background: rgba(239, 246, 255, .9); color: #1d4ed8; }
.sender-chip > span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sender-chip > .el-icon { flex: none; color: #94a3b8; font-size: 13px; }
</style>
