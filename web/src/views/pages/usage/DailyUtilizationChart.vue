<template>
  <div
    class="day-chart"
    tabindex="0"
    role="group"
    aria-label="逐日利用率"
    @mouseleave="active = -1"
    @blur="active = -1"
    @keydown.left.prevent="move(-1)"
    @keydown.right.prevent="move(1)"
    @keydown.esc="active = -1"
  >
    <div class="day-axis" aria-hidden="true"><span>100%</span><span>50%</span><span>0</span></div>
    <div class="day-plot">
      <i class="day-grid top" /><i class="day-grid mid" />
      <div v-for="(row, index) in rows" :key="row.date" class="day-col" :class="{ active: index === active }" @mouseenter="active = index" @click="active = index">
        <span v-if="index === peak" class="day-peak" :style="{ bottom: `${barHeight(row)}%` }">{{ pctText(row.utilization_pct, 0) }}</span>
        <span class="day-bar" :style="{ height: `${barHeight(row)}%` }" />
      </div>
      <div v-if="current" class="day-tip" role="status" :style="{ left: `${tipAt}%`, transform: `translateX(-${tipAt}%)` }">
        <span>{{ current.date }}</span>
        <strong>{{ pctText(current.utilization_pct) }}</strong>
        <span>{{ `占用 ${hoursText(current.active_gpu_hours)} / ${hoursText(current.capacity_gpu_hours, 0)} 卡时` }}</span>
        <span>{{ `活跃用户 ${current.active_users}` }}</span>
        <span>{{ `积分 ${pointsText(current.points_consumed)}` }}</span>
      </div>
    </div>
    <div class="day-labels" aria-hidden="true">
      <span v-for="(row, index) in rows" :key="row.date">{{ index % labelStep === 0 ? row.date.slice(5) : "" }}</span>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import type { CapacityTrendDay } from "../../../lib/api";
import { deviceState } from "../../../lib/device";
import { pctText } from "../status/statusFormat";
import { hoursText, pointsText } from "./capacityFormat";

// One column per day on a fixed 0–100% axis. The table view next to it lists the same
// values, so the tooltip only adds convenience; arrow keys move it from the keyboard.
const props = defineProps<{ rows: CapacityTrendDay[] }>();

const active = ref(-1);
const current = computed(() => props.rows[active.value] ?? null);
const tipAt = computed(() => ((active.value + 0.5) / Math.max(1, props.rows.length)) * 100);
const labelStep = computed(() => Math.max(1, Math.ceil(props.rows.length / (deviceState.isMobile ? 5 : 10))));
const peak = computed(() => {
  let best = -1;
  props.rows.forEach((row, index) => {
    if ((row.utilization_pct ?? 0) > (props.rows[best]?.utilization_pct ?? 0)) best = index;
  });
  return best;
});

watch(
  () => props.rows,
  () => {
    active.value = -1;
  },
);

function barHeight(row: CapacityTrendDay): number {
  return Math.min(100, Math.max(0, row.utilization_pct ?? 0));
}

function move(step: number): void {
  if (!props.rows.length) return;
  const start = active.value < 0 ? (step > 0 ? -1 : props.rows.length) : active.value;
  active.value = Math.min(props.rows.length - 1, Math.max(0, start + step));
}
</script>

<style scoped>
.day-chart { display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 6px 10px; padding-top: 18px; border-radius: 8px; outline: none; }
.day-chart:focus-visible { box-shadow: 0 0 0 2px rgba(37, 99, 235, .45); }
.day-axis { display: flex; height: 170px; flex-direction: column; justify-content: space-between; color: #64748b; font-size: 11px; line-height: 1; text-align: right; font-variant-numeric: tabular-nums; }
.day-axis span:first-child { transform: translateY(-50%); }
.day-axis span:last-child { transform: translateY(50%); }
.day-plot { position: relative; display: flex; align-items: stretch; height: 170px; border-bottom: 1px solid #cbd5e1; }
.day-grid { position: absolute; left: 0; right: 0; height: 1px; background: #e8edf4; pointer-events: none; }
.day-grid.top { top: 0; }
.day-grid.mid { top: 50%; }
.day-col { position: relative; display: flex; flex: 1 1 0; align-items: flex-end; justify-content: center; min-width: 0; padding: 0 1px; }
.day-bar { width: 100%; max-width: 24px; border-radius: 4px 4px 0 0; background: #2563eb; transition: height .25s ease, background-color .15s ease; }
.day-col.active .day-bar { background: #60a5fa; }
.day-col.active { background: rgba(148, 163, 184, .1); }
.day-peak { position: absolute; left: 50%; margin-bottom: 3px; color: #334155; font-size: 11px; font-weight: 650; line-height: 1; transform: translateX(-50%); white-space: nowrap; pointer-events: none; }
.day-tip { position: absolute; top: 6px; z-index: 2; display: flex; flex-direction: column; gap: 2px; padding: 8px 11px; border: 1px solid #e2e8f0; border-radius: 10px; background: rgba(255, 255, 255, .97); box-shadow: 0 8px 22px rgba(15, 23, 42, .13); color: #64748b; font-size: 12px; line-height: 1.4; white-space: nowrap; pointer-events: none; font-variant-numeric: tabular-nums; }
.day-tip strong { color: #0f172a; font-size: 17px; line-height: 1.25; }
.day-labels { display: flex; grid-column: 2; color: #64748b; font-size: 11px; font-variant-numeric: tabular-nums; }
.day-labels span { display: flex; flex: 1 1 0; justify-content: center; min-width: 0; white-space: nowrap; overflow: visible; }
</style>
