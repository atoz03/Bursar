<template>
  <el-popover
    :trigger="isTouch ? 'click' : 'hover'"
    :placement="placement"
    :width="width"
    popper-class="info-tip-popper"
  >
    <template #reference>
      <button
        type="button"
        class="info-tip-trigger"
        :class="`tone-${tone}`"
        :aria-label="ariaLabel"
        @click.stop
      >
        <el-icon :size="14">
          <WarningFilled v-if="tone === 'warning'" />
          <InfoFilled v-else />
        </el-icon>
      </button>
    </template>
    <div class="info-tip-body">
      <div v-if="content" class="info-tip-line">{{ content }}</div>
      <ul v-if="items && items.length > 0" class="info-tip-list">
        <li v-for="(line, idx) in items" :key="idx">{{ line }}</li>
      </ul>
    </div>
  </el-popover>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { InfoFilled, WarningFilled } from "@element-plus/icons-vue";
import { deviceState } from "../lib/device";

withDefaults(
  defineProps<{
    content?: string;
    items?: string[];
    tone?: "info" | "warning";
    placement?: "top" | "bottom" | "left" | "right" | "bottom-start" | "top-start" | "bottom-end" | "top-end";
    width?: number;
    ariaLabel?: string;
  }>(),
  {
    content: "",
    items: () => [],
    tone: "info",
    placement: "bottom-start",
    width: 300,
    ariaLabel: "说明",
  },
);

const isTouch = computed(() => deviceState.isTouch || deviceState.isMobile);
</script>

<style scoped>
.info-tip-trigger {
  width: 22px;
  height: 22px;
  padding: 0;
  margin-left: 4px;
  border: 1px solid transparent;
  border-radius: 999px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  vertical-align: middle;
  cursor: pointer;
  flex: 0 0 auto;
  transition: transform 0.2s cubic-bezier(0.22, 1.24, 0.36, 1), background-color 0.18s ease, border-color 0.18s ease;
}
.info-tip-trigger.tone-info {
  color: #3b82f6;
  background: rgba(59, 130, 246, 0.1);
  border-color: rgba(59, 130, 246, 0.22);
}
.info-tip-trigger.tone-info:hover {
  background: rgba(59, 130, 246, 0.18);
  transform: scale(1.08);
}
.info-tip-trigger.tone-warning {
  color: #d97706;
  background: rgba(245, 158, 11, 0.12);
  border-color: rgba(245, 158, 11, 0.28);
}
.info-tip-trigger.tone-warning:hover {
  background: rgba(245, 158, 11, 0.22);
  transform: scale(1.08);
}
.info-tip-body {
  font-size: 12.5px;
  line-height: 1.55;
  color: #334155;
}
.info-tip-line {
  margin: 0;
}
.info-tip-list {
  margin: 0;
  padding-left: 16px;
  display: flex;
  flex-direction: column;
  gap: 5px;
}
</style>
