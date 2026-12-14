// Desktop-only pointer specular for the Liquid Glass surfaces in styles/liquid-glass.css.
// One passive pointermove listener on the document; positions are written at most once
// per animation frame and only while the pointer moves over a glass target, so the page
// is idle when the pointer is still. Disabled on the mobile UI and for reduced motion.

const TARGET_SELECTOR = ".ops-page-hero, .ops-metric-card, .board-wrap .panel, .node-card, .rack-card";

let initialized = false;
let activeTarget: HTMLElement | null = null;
let rafId: number | null = null;
let scrollTimer: number | null = null;
let scrolling = false;
let pointerX = 0;
let pointerY = 0;
let finePointer: MediaQueryList | null = null;
let reducedMotion: MediaQueryList | null = null;

function clampPercent(value: number): number {
  return Math.max(0, Math.min(100, value));
}

function isEnabled(): boolean {
  if (scrolling) return false;
  if (document.documentElement.classList.contains("is-mobile-ui")) return false;
  if (reducedMotion?.matches) return false;
  return Boolean(finePointer?.matches);
}

function setActive(next: HTMLElement | null) {
  if (next === activeTarget) return;
  activeTarget?.removeAttribute("data-lg-hover");
  activeTarget = next;
  activeTarget?.setAttribute("data-lg-hover", "1");
}

function flush() {
  rafId = null;
  if (scrolling) return;
  const target = activeTarget;
  if (!target) return;
  const rect = target.getBoundingClientRect();
  if (rect.width <= 0 || rect.height <= 0) return;
  target.style.setProperty("--lg-x", `${clampPercent(((pointerX - rect.left) / rect.width) * 100).toFixed(1)}%`);
  target.style.setProperty("--lg-y", `${clampPercent(((pointerY - rect.top) / rect.height) * 100).toFixed(1)}%`);
}

function onPointerMove(event: PointerEvent) {
  if (event.pointerType !== "mouse" || !isEnabled()) {
    setActive(null);
    return;
  }
  const target = event.target instanceof Element ? (event.target.closest(TARGET_SELECTOR) as HTMLElement | null) : null;
  setActive(target);
  if (!target) return;
  pointerX = event.clientX;
  pointerY = event.clientY;
  if (rafId === null) rafId = window.requestAnimationFrame(flush);
}

function onScroll() {
  scrolling = true;
  if (rafId !== null) {
    window.cancelAnimationFrame(rafId);
    rafId = null;
  }
  setActive(null);
  if (scrollTimer !== null) window.clearTimeout(scrollTimer);
  scrollTimer = window.setTimeout(() => {
    scrollTimer = null;
    scrolling = false;
  }, 120);
}

function clearActive() {
  setActive(null);
}

export function setupLiquidGlass() {
  if (initialized || typeof window === "undefined" || typeof document === "undefined") return;
  initialized = true;
  finePointer = window.matchMedia?.("(hover: hover) and (pointer: fine)") ?? null;
  reducedMotion = window.matchMedia?.("(prefers-reduced-motion: reduce)") ?? null;
  document.addEventListener("pointermove", onPointerMove, { passive: true });
  document.documentElement.addEventListener("pointerleave", clearActive, { passive: true });
  window.addEventListener("scroll", onScroll, { passive: true });
  window.addEventListener("blur", clearActive);
}
