<template>
  <div ref="hostRef" class="holiday-atmosphere" :class="{ 'is-preview': holidayState.preview }" aria-hidden="true">
    <canvas ref="canvasRef" />
  </div>
</template>

<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref } from "vue";
import { startEffect, type DrawFrame, type View } from "../lib/atmosphere";
import { holidayState, type AtmosphereEffect } from "../lib/holiday";

// The page effect of a holiday campaign, drawn over the content area and under the header,
// the menu and every dialog. It never takes clicks. Browsers run no animation frames in a
// hidden tab, so it also pauses there.
const props = defineProps<{ effect: AtmosphereEffect }>();

// About 30 frames a second on at most 3 million pixels stays cheap on large screens.
const FRAME_MS = 32;
const MAX_PIXELS = 3_000_000;

const hostRef = ref<HTMLElement | null>(null);
const canvasRef = ref<HTMLCanvasElement | null>(null);
const view: View = { width: 0, height: 0, contentLeft: 0, contentTop: 0 };
let draw: DrawFrame | null = null;
let scale = 1;
let frame = 0;
let last = 0;
let observer: ResizeObserver | null = null;

function measureChrome(): { contentLeft: number; contentTop: number } {
  if (holidayState.preview || typeof document === "undefined") {
    return { contentLeft: 0, contentTop: 0 };
  }
  const isMobile = document.documentElement.classList.contains("is-mobile-ui");
  const headerEl = document.querySelector<HTMLElement>(isMobile ? ".mobile-bar" : ".el-header");
  const asideEl = isMobile ? null : document.querySelector<HTMLElement>(".aside");
  const contentTop = headerEl ? Math.round(headerEl.getBoundingClientRect().bottom) : isMobile ? 48 : 64;
  const contentLeft = asideEl ? Math.round(asideEl.getBoundingClientRect().right) : 0;
  return {
    contentLeft: Math.max(0, contentLeft),
    contentTop: Math.max(0, contentTop),
  };
}

function resize() {
  const host = hostRef.value;
  const canvas = canvasRef.value;
  if (!host?.clientWidth || !host.clientHeight || !canvas) return;
  const chrome = measureChrome();
  // Mobile browsers change the height while scrolling; only a new width or chrome shift starts over.
  const restart = view.width !== host.clientWidth || view.contentLeft !== chrome.contentLeft;
  view.width = host.clientWidth;
  view.height = host.clientHeight;
  view.contentLeft = chrome.contentLeft;
  view.contentTop = chrome.contentTop;
  scale = Math.min(window.devicePixelRatio || 1, 1.5, Math.sqrt(MAX_PIXELS / (view.width * view.height)));
  canvas.width = Math.round(view.width * scale);
  canvas.height = Math.round(view.height * scale);
  if (restart || !draw) draw = startEffect(props.effect, view);
}

function tick(now: number) {
  frame = window.requestAnimationFrame(tick);
  if (now - last < FRAME_MS) return;
  const dt = Math.min(0.1, (now - last) / 1000);
  last = now;
  const ctx = canvasRef.value?.getContext("2d");
  if (!ctx || !draw) return;
  ctx.setTransform(scale, 0, 0, scale, 0, 0);
  ctx.clearRect(0, 0, view.width, view.height);
  draw(ctx, now / 1000, dt);
}

onMounted(() => {
  resize();
  observer = new ResizeObserver(resize);
  if (hostRef.value) observer.observe(hostRef.value);
  frame = window.requestAnimationFrame(tick);
});

onBeforeUnmount(() => {
  observer?.disconnect();
  window.cancelAnimationFrame(frame);
});
</script>

<style scoped>
/* Full-viewport non-interactive layer above header/sidebar chrome and below dialogs (z-index 2000+). */
.holiday-atmosphere {
  position: fixed;
  inset: 0;
  z-index: 40;
  pointer-events: none;
  animation: atmosphereEnter 0.8s ease-out;
}
.holiday-atmosphere.is-preview {
  inset: 0;
  z-index: 9999;
}
.holiday-atmosphere canvas {
  display: block;
  width: 100%;
  height: 100%;
}
@keyframes atmosphereEnter {
  from { opacity: 0; }
}
</style>
