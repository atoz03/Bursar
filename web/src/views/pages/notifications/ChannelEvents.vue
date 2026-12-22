<template>
  <el-popover :trigger="deviceState.isMobile ? 'click' : 'hover'" :width="280" :disabled="events.length <= SHOWN" placement="bottom-start">
    <template #reference>
      <div class="event-tags">
        <el-tag v-for="event in events.slice(0, SHOWN)" :key="event.key" size="small" effect="light" :type="priorityTagType(event.priority)">{{ event.label }}</el-tag>
        <span v-if="events.length > SHOWN" class="event-more">{{ `+${events.length - SHOWN}` }}</span>
        <span v-if="!events.length" class="event-more">-</span>
      </div>
    </template>
    <ul class="event-list">
      <li v-for="event in events" :key="event.key">
        <span>{{ event.label }}</span>
        <el-tag size="small" effect="light" :type="priorityTagType(event.priority)">{{ priorityShortLabel(event.priority) }}</el-tag>
      </li>
    </ul>
  </el-popover>
</template>

<script setup lang="ts">
import { deviceState } from "../../../lib/device";
import { priorityShortLabel, priorityTagType } from "../../../lib/notificationPriority";

// What a channel subscribes to: the first tags in the row, everything in a popover.
export type ChannelEvent = { key: string; label: string; priority: string };

defineProps<{ events: ChannelEvent[] }>();

const SHOWN = 2;
</script>

<style scoped>
.event-tags { display: flex; align-items: center; flex-wrap: wrap; gap: 5px; }
.event-more { color: #64748b; font-size: 12px; font-weight: 600; font-variant-numeric: tabular-nums; }
.event-list { display: flex; flex-direction: column; gap: 7px; margin: 0; padding: 0; list-style: none; }
.event-list li { display: flex; align-items: center; justify-content: space-between; gap: 12px; color: #334155; font-size: 13px; }
</style>
