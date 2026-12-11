import { reactive } from "vue";

const MOBILE_UA_RE = /Android|webOS|iPhone|iPad|iPod|BlackBerry|IEMobile|Opera Mini|Mobile|HarmonyOS|MicroMessenger/i;
const MOBILE_BREAKPOINT_PX = 920;

export function detectMobileUA(): boolean {
  if (typeof navigator === "undefined") return false;
  const ua = String(navigator.userAgent || "");
  if (MOBILE_UA_RE.test(ua)) return true;
  const uaData = (navigator as Navigator & { userAgentData?: { mobile?: boolean } }).userAgentData;
  if (uaData?.mobile) return true;
  return false;
}

export function detectTouchDevice(): boolean {
  if (typeof window === "undefined") return false;
  if ("ontouchstart" in window) return true;
  if (typeof navigator !== "undefined" && Number(navigator.maxTouchPoints || 0) > 0) return true;
  return Boolean(window.matchMedia?.("(pointer: coarse)")?.matches);
}

export const deviceState = reactive({
  isMobileUA: detectMobileUA(),
  isTouch: detectTouchDevice(),
  viewportWidth: typeof window !== "undefined" ? window.innerWidth : 1280,
  isNarrow: typeof window !== "undefined" ? window.innerWidth <= MOBILE_BREAKPOINT_PX : false,
  isMobile: false,
});

function applyDocumentClasses() {
  if (typeof document === "undefined") return;
  const cl = document.documentElement.classList;
  cl.toggle("is-mobile-ua", deviceState.isMobileUA);
  cl.toggle("is-touch-device", deviceState.isTouch);
  cl.toggle("is-mobile-ui", deviceState.isMobile);
}

export function syncDeviceState() {
  if (typeof window === "undefined") return;
  deviceState.isMobileUA = detectMobileUA();
  deviceState.isTouch = detectTouchDevice();
  deviceState.viewportWidth = window.innerWidth;
  deviceState.isNarrow = window.innerWidth <= MOBILE_BREAKPOINT_PX;
  deviceState.isMobile = deviceState.isMobileUA || deviceState.isNarrow;
  applyDocumentClasses();
}

let initialized = false;
let rafId: number | null = null;

function scheduleSync() {
  if (typeof window === "undefined") return;
  if (rafId !== null) return;
  rafId = window.requestAnimationFrame(() => {
    rafId = null;
    syncDeviceState();
  });
}

export function setupDeviceDetection() {
  syncDeviceState();
  if (initialized || typeof window === "undefined") return;
  initialized = true;
  window.addEventListener("resize", scheduleSync, { passive: true });
  window.addEventListener("orientationchange", scheduleSync, { passive: true });
}
