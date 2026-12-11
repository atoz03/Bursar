<template>
  <div v-if="isFlat" class="mobile-seg-tabs" role="tablist" :aria-label="ariaLabel">
    <button
      v-for="item in items"
      :key="item.key"
      type="button"
      role="tab"
      class="mobile-seg-tab"
      :class="{ active: item.key === modelValue }"
      :aria-selected="item.key === modelValue"
      :disabled="item.disabled"
      @click="select(item.key)"
    >
      <span>{{ item.label }}</span><em v-if="showCount(item)">{{ item.count }}</em>
    </button>
  </div>
  <div
    v-else
    ref="trackRef"
    class="glass-tabs"
    :class="{ 'is-ready': ready, 'is-small': size === 'small' }"
    role="tablist"
    :aria-label="ariaLabel"
    @keydown="onKeydown"
  >
    <span class="glass-tabs__lens" :class="{ 'is-hidden': !hasActive }" aria-hidden="true">
      <span ref="lensBodyRef" class="glass-tabs__lens-body" />
    </span>
    <button
      v-for="item in items"
      :key="item.key"
      type="button"
      role="tab"
      class="glass-tabs__tab"
      :class="{ 'is-active': item.key === modelValue }"
      :data-key="item.key"
      :aria-selected="item.key === modelValue"
      :tabindex="item.key === modelValue ? 0 : -1"
      :disabled="item.disabled"
      @click="select(item.key)"
    >
      <span class="glass-tabs__label">{{ item.label }}</span>
      <em v-if="showCount(item)" class="glass-tabs__count">{{ item.count }}</em>
      <i v-if="item.dot" class="glass-tabs__dot" />
    </button>
  </div>
</template>

<script lang="ts">
export type GlassTabItem<K extends string = string> = {
  key: K;
  label: string;
  count?: number | string | null;
  dot?: boolean;
  disabled?: boolean;
};
</script>

<script setup lang="ts" generic="K extends string">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { deviceState } from "../lib/device";

// Segmented workspace tabs. On desktop a glass lens travels between tabs on a spring
// (it stretches toward the target, then settles); on mobile the same tabs render as
// the flat .mobile-seg-tabs strip from mobile.css, with no blur and no animation.
const props = withDefaults(
  defineProps<{
    modelValue: K;
    items: GlassTabItem<K>[];
    flat?: boolean | null;
    size?: "default" | "small";
    ariaLabel?: string;
  }>(),
  {
    flat: null,
    size: "default",
    ariaLabel: undefined,
  },
);

const emit = defineEmits<{
  (e: "update:modelValue", value: K): void;
  (e: "change", value: K): void;
}>();

const isFlat = computed(() => props.flat ?? deviceState.isMobile);
const hasActive = computed(() => props.items.some((item) => item.key === props.modelValue));
const trackRef = ref<HTMLElement | null>(null);
const lensBodyRef = ref<HTMLElement | null>(null);
const ready = ref(false);
let resizeObserver: ResizeObserver | null = null;
let placeFrame: number | null = null;
let lastX: number | null = null;

function showCount(item: GlassTabItem<K>): boolean {
  return item.count !== undefined && item.count !== null && item.count !== "";
}

function select(key: K) {
  const item = props.items.find((entry) => entry.key === key);
  if (!item || item.disabled || key === props.modelValue) return;
  emit("update:modelValue", key);
  emit("change", key);
}

function tabElement(key: K): HTMLElement | null {
  const track = trackRef.value;
  if (!track) return null;
  for (const el of Array.from(track.querySelectorAll<HTMLElement>(".glass-tabs__tab"))) {
    if (el.dataset.key === key) return el;
  }
  return null;
}

function reducedMotion(): boolean {
  return typeof window !== "undefined" && !!window.matchMedia?.("(prefers-reduced-motion: reduce)")?.matches;
}

function playTravel(dx: number) {
  const body = lensBodyRef.value;
  if (!body || typeof body.animate !== "function" || reducedMotion()) return;
  const stretch = Math.min(0.16, 0.05 + Math.abs(dx) / 1400);
  body.style.transformOrigin = dx > 0 ? "left center" : "right center";
  body.animate(
    [
      { transform: "scale(1, 1)" },
      { transform: `scale(${1 + stretch}, ${1 - stretch * 0.45})`, offset: 0.32 },
      { transform: `scale(${1 - stretch * 0.22}, ${1 + stretch * 0.1})`, offset: 0.68 },
      { transform: "scale(1, 1)" },
    ],
    { duration: 560, easing: "cubic-bezier(0.22, 1, 0.36, 1)" },
  );
}

function keepVisible(el: HTMLElement) {
  const track = trackRef.value;
  if (!track || track.scrollWidth <= track.clientWidth + 1) return;
  const left = el.offsetLeft - 12;
  const right = el.offsetLeft + el.offsetWidth + 12;
  if (left < track.scrollLeft) track.scrollTo({ left, behavior: reducedMotion() ? "auto" : "smooth" });
  else if (right > track.scrollLeft + track.clientWidth) {
    track.scrollTo({ left: right - track.clientWidth, behavior: reducedMotion() ? "auto" : "smooth" });
  }
}

function place(travel: boolean) {
  const track = trackRef.value;
  const el = tabElement(props.modelValue);
  if (!track || !el) return;
  const x = el.offsetLeft;
  const w = el.offsetWidth;
  track.style.setProperty("--gt-lens-x", `${x}px`);
  track.style.setProperty("--gt-lens-w", `${w}px`);
  if (travel && ready.value && lastX !== null && Math.abs(x - lastX) > 1) playTravel(x - lastX);
  lastX = x;
  if (travel) keepVisible(el);
  if (!ready.value) {
    // Enable transitions only after the first placement, so the lens does not slide in from 0.
    window.requestAnimationFrame(() => {
      ready.value = true;
    });
  }
}

function schedulePlace() {
  if (placeFrame !== null) return;
  placeFrame = window.requestAnimationFrame(() => {
    placeFrame = null;
    place(false);
  });
}

function observeTabs() {
  if (!resizeObserver) return;
  resizeObserver.disconnect();
  const track = trackRef.value;
  if (!track) return;
  resizeObserver.observe(track);
  for (const el of Array.from(track.querySelectorAll<HTMLElement>(".glass-tabs__tab"))) resizeObserver.observe(el);
}

function setupTrack() {
  if (isFlat.value) return;
  ready.value = false;
  lastX = null;
  observeTabs();
  place(false);
}

onMounted(() => {
  if (typeof ResizeObserver !== "undefined") resizeObserver = new ResizeObserver(schedulePlace);
  setupTrack();
});

onBeforeUnmount(() => {
  resizeObserver?.disconnect();
  resizeObserver = null;
  if (placeFrame !== null) window.cancelAnimationFrame(placeFrame);
});

watch(
  () => props.modelValue,
  () => {
    if (isFlat.value) return;
    void nextTick(() => place(true));
  },
);

watch(
  () => props.items.map((item) => `${item.key}\u0000${item.label}\u0000${item.count ?? ""}\u0000${item.dot ? 1 : 0}`).join("\u0001"),
  () => {
    if (isFlat.value) return;
    void nextTick(() => {
      observeTabs();
      place(false);
    });
  },
);

watch(isFlat, () => {
  void nextTick(setupTrack);
});

function onKeydown(event: KeyboardEvent) {
  if (!["ArrowLeft", "ArrowRight", "Home", "End"].includes(event.key)) return;
  const enabled = props.items.filter((item) => !item.disabled);
  if (!enabled.length) return;
  const current = enabled.findIndex((item) => item.key === props.modelValue);
  let next = current;
  if (event.key === "ArrowLeft") next = current <= 0 ? enabled.length - 1 : current - 1;
  else if (event.key === "ArrowRight") next = current >= enabled.length - 1 ? 0 : current + 1;
  else if (event.key === "Home") next = 0;
  else next = enabled.length - 1;
  event.preventDefault();
  const key = enabled[next].key;
  select(key);
  void nextTick(() => tabElement(key)?.focus());
}
</script>

<style scoped>
.glass-tabs {
  --gt-pad: 3px;
  --gt-radius: 12px;
  --gt-tab-height: 32px;
  --gt-spring: cubic-bezier(0.22, 1.28, 0.36, 1);
  position: relative;
  display: inline-flex;
  align-items: stretch;
  gap: 2px;
  min-width: 0;
  max-width: 100%;
  padding: var(--gt-pad);
  overflow-x: auto;
  overflow-y: hidden;
  scrollbar-width: none;
  border: 1px solid rgba(255, 255, 255, 0.72);
  border-radius: var(--gt-radius);
  background: rgba(226, 232, 240, 0.62);
  box-shadow:
    inset 0 1px 2px rgba(15, 23, 42, 0.07),
    0 0 0 1px rgba(148, 163, 184, 0.14),
    0 1px 0 rgba(255, 255, 255, 0.75);
  isolation: isolate;
  vertical-align: middle;
}
.glass-tabs::-webkit-scrollbar {
  display: none;
}
.glass-tabs.is-small {
  --gt-radius: 10px;
  --gt-tab-height: 28px;
}

.glass-tabs__lens {
  position: absolute;
  top: var(--gt-pad);
  bottom: var(--gt-pad);
  left: 0;
  z-index: 0;
  width: var(--gt-lens-w, 0px);
  border-radius: calc(var(--gt-radius) - var(--gt-pad));
  transform: translate3d(var(--gt-lens-x, 0px), 0, 0);
  pointer-events: none;
  opacity: 0;
}
.glass-tabs.is-ready .glass-tabs__lens {
  opacity: 1;
  transition:
    transform 0.56s var(--gt-spring),
    width 0.46s var(--gt-spring),
    opacity 0.2s ease;
}
.glass-tabs.is-ready .glass-tabs__lens.is-hidden {
  opacity: 0;
}
.glass-tabs__lens-body {
  position: absolute;
  inset: 0;
  border-radius: inherit;
  background:
    radial-gradient(120% 90% at 30% 0%, rgba(255, 255, 255, 0.95), rgba(255, 255, 255, 0) 60%),
    linear-gradient(180deg, rgba(255, 255, 255, 0.96), rgba(248, 250, 255, 0.84));
  box-shadow:
    0 0 0 0.5px rgba(148, 163, 184, 0.38),
    0 1px 2px rgba(15, 23, 42, 0.08),
    0 3px 10px -3px rgba(30, 58, 138, 0.2),
    inset 0 1px 0 rgba(255, 255, 255, 1),
    inset 0 -1px 0 rgba(148, 163, 184, 0.2);
  will-change: transform;
}

.glass-tabs__tab {
  position: relative;
  z-index: 1;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  flex: 0 0 auto;
  height: var(--gt-tab-height);
  padding: 0 14px;
  border: 0;
  border-radius: calc(var(--gt-radius) - var(--gt-pad));
  background: transparent;
  color: #5b6b80;
  font: inherit;
  font-size: 13px;
  font-weight: 650;
  line-height: 1;
  white-space: nowrap;
  cursor: pointer;
  transition:
    color 0.2s ease,
    transform 0.34s var(--gt-spring);
}
.glass-tabs.is-small .glass-tabs__tab {
  padding: 0 11px;
  font-size: 12px;
}
.glass-tabs__tab:hover:not(:disabled) {
  color: #1e293b;
}
.glass-tabs__tab.is-active {
  color: #0f172a;
}
.glass-tabs__tab:active:not(:disabled) {
  transform: scale(0.955);
}
.glass-tabs__tab:focus-visible {
  outline: 2px solid rgba(37, 99, 235, 0.55);
  outline-offset: -2px;
}
.glass-tabs__tab:disabled {
  cursor: not-allowed;
  opacity: 0.45;
}
.glass-tabs__count {
  min-width: 20px;
  height: 18px;
  padding: 0 6px;
  border-radius: 999px;
  background: rgba(100, 116, 139, 0.12);
  color: #64748b;
  font-size: 11px;
  font-style: normal;
  font-weight: 700;
  line-height: 18px;
  text-align: center;
  font-variant-numeric: tabular-nums;
  transition:
    background-color 0.2s ease,
    color 0.2s ease;
}
.glass-tabs__tab.is-active .glass-tabs__count {
  background: rgba(37, 99, 235, 0.12);
  color: #1d4ed8;
}
.glass-tabs__dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: #ef4444;
  box-shadow: 0 0 0 2px rgba(239, 68, 68, 0.16);
}

@media (hover: hover) and (pointer: fine) {
  .glass-tabs {
    background: rgba(226, 232, 240, 0.48);
    -webkit-backdrop-filter: blur(14px) saturate(155%);
    backdrop-filter: blur(14px) saturate(155%);
  }
}

@media (prefers-reduced-motion: reduce) {
  .glass-tabs.is-ready .glass-tabs__lens,
  .glass-tabs__tab {
    transition: none;
  }
}
</style>
