<template>
  <span v-if="value === null" class="muted">-</span>
  <div v-else class="usage-cell">
    <span class="usage-track"><i :style="{ width: `${Math.min(100, Math.max(0, value))}%` }" /></span>
    <b>{{ pctText(value) }}</b>
  </div>
</template>

<script setup lang="ts">
import { pctText } from "../status/statusFormat";

// Bar plus number, shared by the capacity tables; "-" when the row has no GPU capacity.
defineProps<{ value: number | null }>();
</script>

<style scoped src="../status/statusPanel.css"></style>
