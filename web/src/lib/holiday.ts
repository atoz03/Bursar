import { computed, reactive } from "vue";
import { ApiClient, type ActiveHolidayCampaign, type HolidayEffect, type HolidayPreset } from "./api";
import { authState } from "./authStore";
import { settingsState } from "./settingsStore";
import { pickText } from "./uiLocale";

// The running holiday campaign as every account sees it: its discount and the page effect.
// The layout polls it; an effect can be switched off for this browser.

export type AtmosphereEffect = Exclude<HolidayEffect, "auto" | "none">;

const EFFECT_LABELS: Record<HolidayEffect, string> = {
  auto: "按节日自动选择",
  none: "无特效",
  snow: "飘雪",
  lantern_fireworks: "灯笼烟花",
  confetti: "彩纸",
  petals: "花瓣",
  matrix: "代码雨",
  halloween: "蝙蝠南瓜",
  moonlight: "明月桂花",
  fireflies: "萤火虫",
};

export const HOLIDAY_EFFECTS = Object.keys(EFFECT_LABELS) as HolidayEffect[];

export function holidayEffectLabel(effect: HolidayEffect): string {
  return EFFECT_LABELS[effect] ?? effect;
}

// As resolveHolidayEffect in the controller: a custom campaign falls back to confetti.
export function resolveHolidayEffect(effect: HolidayEffect, preset?: HolidayPreset): Exclude<HolidayEffect, "auto"> {
  if (effect !== "auto") return effect;
  const own = preset?.atmosphere_effect;
  return own && own !== "auto" ? own : "confetti";
}

export function holidayDiscountText(rate: number): string {
  if (rate <= 0) return pickText("免费", "Free");
  if (rate >= 1) return pickText("原价", "List Price");
  const tenths = Math.round(rate * 1000) / 100;
  const percentOff = Math.round((1 - rate) * 10000) / 100;
  return pickText(`${tenths} 折`, `${percentOff}% off`);
}

const EFFECTS_KEY = "gpuops_holiday_effects";
const BANNER_DISMISSED_KEY = "gpuops_holiday_banner_dismissed";
const PREVIEW_MS = 8000;

function loadEffectsOn(): boolean {
  try {
    return localStorage.getItem(EFFECTS_KEY) !== "off";
  } catch {
    return true;
  }
}

function campaignKey(c: ActiveHolidayCampaign | null): string {
  if (!c) return "";
  return `${c.name}|${c.start_at}|${c.end_at}`;
}

function loadDismissedBannerKey(): string {
  try {
    return localStorage.getItem(BANNER_DISMISSED_KEY) || "";
  } catch {
    return "";
  }
}

export const holidayState = reactive({
  campaign: null as ActiveHolidayCampaign | null,
  effectsOn: loadEffectsOn(),
  dismissedBannerKey: loadDismissedBannerKey(),
  // An effect an administrator is trying out; it plays above dialogs for a few seconds.
  preview: null as AtmosphereEffect | null,
  reducedMotion: false,
});

const motionQuery = typeof window === "undefined" ? undefined : window.matchMedia?.("(prefers-reduced-motion: reduce)");
if (motionQuery) {
  holidayState.reducedMotion = motionQuery.matches;
  motionQuery.addEventListener("change", (event) => {
    holidayState.reducedMotion = event.matches;
  });
}

const campaignEffect = computed<AtmosphereEffect | null>(() => {
  const effect = holidayState.campaign?.atmosphere_effect ?? "none";
  return effect === "none" ? null : effect;
});

export const canToggleEffects = computed(() => campaignEffect.value !== null);
export const shownEffect = computed(() => holidayState.preview ?? (holidayState.effectsOn ? campaignEffect.value : null));

export const showHolidayBanner = computed(() => {
  const c = holidayState.campaign;
  const key = campaignKey(c);
  return !!(c && c.discount_enabled && key && holidayState.dismissedBannerKey !== key);
});

export function dismissHolidayBanner(): void {
  const key = campaignKey(holidayState.campaign);
  if (!key) return;
  holidayState.dismissedBannerKey = key;
  try {
    localStorage.setItem(BANNER_DISMISSED_KEY, key);
  } catch {
    // Applies until the page is reloaded.
  }
}

export function toggleEffects(): void {
  holidayState.effectsOn = !holidayState.effectsOn;
  try {
    localStorage.setItem(EFFECTS_KEY, holidayState.effectsOn ? "on" : "off");
  } catch {
    // Applies until the page is reloaded.
  }
}

let previewTimer: number | undefined;

export function previewEffect(effect: AtmosphereEffect | null): void {
  window.clearTimeout(previewTimer);
  holidayState.preview = effect;
  if (effect) previewTimer = window.setTimeout(() => (holidayState.preview = null), PREVIEW_MS);
}

export async function refreshHoliday(): Promise<void> {
  const username = authState.authenticated ? authState.username : "";
  if (!username) {
    holidayState.campaign = null;
    return;
  }
  const { campaign } = await new ApiClient(settingsState.baseUrl).userHolidayActive();
  if (username === authState.username) holidayState.campaign = campaign;
}
