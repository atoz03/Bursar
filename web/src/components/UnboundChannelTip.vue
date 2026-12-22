<template>
  <div v-if="lacksNotificationBinding" class="unbound-tip" role="note">
    <el-icon><Bell /></el-icon>
    <span class="unbound-text">{{ tip.text }}</span>
    <InfoTip :content="tip.rule" />
    <el-button size="small" round @click="open">去绑定</el-button>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { useRouter } from "vue-router";
import { Bell } from "@element-plus/icons-vue";
import { inboxState, lacksNotificationBinding } from "../lib/inboxStore";
import InfoTip from "./InfoTip.vue";

// Shown next to an action whose outcome arrives later as a notification, while the user has
// bound neither an email address nor a realtime channel. Renders nothing otherwise.
const props = withDefaults(defineProps<{ priority?: "normal" | "high" | "critical" }>(), { priority: "high" });
// Sent before going to the settings page, so that a dialog around the tip can close.
const emit = defineEmits<{ (e: "leave"): void }>();

const router = useRouter();
const RANK = { normal: 1, high: 2, critical: 3, off: 4 };
const tip = computed(() => {
  const level = inboxState.emailFallback;
  if (RANK[props.priority] >= RANK[level]) {
    return {
      text: "通知只发到注册邮箱",
      rule: "个人消息里也有一份。绑定 QQ、163、Gmail 等常用邮箱（不限校内）或实时通道后，通知会发到绑定的邮箱或通道。",
    };
  }
  const text = "通知只出现在个人消息里";
  // Binding the first address lowers the default level from high to normal, which covers this notice.
  if (level === "high") {
    return { text, rule: "绑定 QQ、163、Gmail 等常用邮箱（不限校内）或实时通道后才会推送。首次绑定邮箱后默认接收「普通及以上」的全部提醒，可随时调整。" };
  }
  // Critical only, or off: binding keeps that choice, so the level has to change as well.
  return { text, rule: "绑定实时通道，或绑定常用邮箱并把邮件兜底设为「普通及以上」后才会推送。" };
});

function open(): void {
  emit("leave");
  void router.push("/user/notifications");
}
</script>

<style scoped>
.unbound-tip {
  display: flex;
  align-items: center;
  gap: 8px;
  min-height: 36px;
  padding: 5px 6px 5px 12px;
  border: 1px solid rgba(251, 191, 36, .42);
  border-radius: 11px;
  background: linear-gradient(100deg, rgba(255, 251, 235, .92), rgba(255, 255, 255, .62));
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, .85);
  color: #475569;
  font-size: 13px;
  line-height: 1.4;
}
.unbound-tip > .el-icon { flex: none; color: #d97706; font-size: 15px; }
.unbound-text { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.unbound-tip :deep(.info-tip-trigger) { flex: none; margin-left: -4px; }
.unbound-tip > .el-button { flex: none; margin-left: auto; }
html.is-mobile-ui .unbound-tip { background: #fffbeb; box-shadow: none; }
</style>
