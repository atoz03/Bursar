<template>
  <svg viewBox="0 0 24 24" width="23" height="23" fill="none" aria-hidden="true" class="holiday-brand-svg">
    <!-- 圣诞/冬日：圣诞树与星顶 -->
    <template v-if="effect === 'snow'">
      <path d="M12 2.2l.85 1.85 2.02.25-1.5 1.38.4 2L12 6.65 10.23 7.68l.4-2-1.5-1.38 2.02-.25L12 2.2z" fill="#fde047" />
      <path d="M12 6.8L7.2 12.6h2.3L6 17.5h12l-3.5-4.9h2.3L12 6.8z" fill="#ffffff" fill-opacity="0.95" />
      <rect x="10.7" y="17.5" width="2.6" height="3.5" rx="0.8" fill="#fde68a" />
      <circle cx="10.3" cy="13.8" r="1" fill="#ef4444" />
      <circle cx="13.9" cy="15.2" r="1" fill="#fbbf24" />
      <circle cx="12" cy="10.8" r="0.9" fill="#38bdf8" />
    </template>

    <!-- 春节/元宵：红金宫灯 -->
    <template v-else-if="effect === 'lantern_fireworks'">
      <path d="M12 2v2.4" stroke="#fde047" stroke-width="1.6" stroke-linecap="round" />
      <rect x="8.6" y="4.2" width="6.8" height="2" rx="0.8" fill="#fde047" />
      <ellipse cx="12" cy="11.4" rx="6.6" ry="5.6" fill="#ffffff" fill-opacity="0.95" />
      <ellipse cx="12" cy="11.4" rx="3.3" ry="5.5" stroke="#dc2626" stroke-width="1.2" />
      <path d="M12 5.9v11" stroke="#dc2626" stroke-width="1.1" />
      <rect x="8.6" y="16.6" width="6.8" height="2" rx="0.8" fill="#fde047" />
      <path d="M10.4 18.7l-.5 3.1M12 18.7v3.4M13.6 18.7l.5 3.1" stroke="#fde047" stroke-width="1.3" stroke-linecap="round" />
    </template>

    <!-- 元旦/庆典：礼花星芒 -->
    <template v-else-if="effect === 'confetti'">
      <path d="M12 3l2.1 5.4L19.8 10l-4.5 3.6 1.5 5.6L12 16.1l-4.8 3.1 1.5-5.6L4.2 10l5.7-1.6L12 3z" fill="#ffffff" fill-opacity="0.95" />
      <circle cx="5.2" cy="5.2" r="1.2" fill="#fde047" />
      <circle cx="19.2" cy="5.8" r="1" fill="#fbcfe8" />
      <circle cx="18.6" cy="18.6" r="1.2" fill="#7dd3fc" />
    </template>

    <!-- 情人节/七夕/清明：樱花花瓣 -->
    <template v-else-if="effect === 'petals'">
      <g fill="#ffffff" fill-opacity="0.95">
        <ellipse cx="12" cy="6.6" rx="2.7" ry="4" />
        <ellipse cx="17.1" cy="10.4" rx="2.7" ry="4" transform="rotate(72 17.1 10.4)" />
        <ellipse cx="15.2" cy="16.4" rx="2.7" ry="4" transform="rotate(144 15.2 16.4)" />
        <ellipse cx="8.8" cy="16.4" rx="2.7" ry="4" transform="rotate(-144 8.8 16.4)" />
        <ellipse cx="6.9" cy="10.4" rx="2.7" ry="4" transform="rotate(-72 6.9 10.4)" />
      </g>
      <circle cx="12" cy="12" r="2.3" fill="#fde047" />
    </template>

    <!-- 程序员节：极客代码 -->
    <template v-else-if="effect === 'matrix'">
      <path d="M8.5 7.5L4 12l4.5 4.5M15.5 7.5L20 12l-4.5 4.5M13.4 5.5l-2.8 13" stroke="#ffffff" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" />
    </template>

    <!-- 万圣节：南瓜灯 -->
    <template v-else-if="effect === 'halloween'">
      <path d="M12 4c0 1.4.4 2.4 1 3" stroke="#bef264" stroke-width="2" stroke-linecap="round" />
      <ellipse cx="12" cy="13.6" rx="7.6" ry="6.2" fill="#ffffff" fill-opacity="0.95" />
      <path d="M8.2 12.6l1.7-2 1.1 2H8.2zM13 12.6l1.1-2 1.7 2H13z" fill="#7c2d12" />
      <path d="M8.5 15.2c1.4 1.8 5.6 1.8 7 0-1.4 2.8-5.6 2.8-7 0z" fill="#7c2d12" />
    </template>

    <!-- 中秋/端午：明月星辰 -->
    <template v-else-if="effect === 'moonlight'">
      <path d="M15.8 4.6a7.5 7.5 0 1 0 3.6 13.6A6.3 6.3 0 0 1 15.8 4.6z" fill="#fde68a" />
      <path d="M17.5 5.2l.7 1.8 1.8.7-1.8.7-.7 1.8-.7-1.8-1.8-.7 1.8-.7.7-1.8z" fill="#ffffff" />
    </template>

    <!-- 萤火虫/夏夜：星光微尘 -->
    <template v-else>
      <path d="M12 3.5l1.9 6.6L20.5 12l-6.6 1.9L12 20.5l-1.9-6.6L3.5 12l6.6-1.9L12 3.5z" fill="#fde68a" />
      <circle cx="18.2" cy="6.2" r="1.3" fill="#ffffff" />
      <circle cx="6.4" cy="17.8" r="1.1" fill="#7dd3fc" />
    </template>
  </svg>
</template>

<script setup lang="ts">
import type { AtmosphereEffect } from "../lib/holiday";

defineProps<{ effect: AtmosphereEffect }>();
</script>

<style scoped>
.holiday-brand-svg {
  display: block;
  filter: drop-shadow(0 1px 3px rgba(0, 0, 0, 0.22));
}
</style>
