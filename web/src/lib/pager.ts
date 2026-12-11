import { computed, reactive, ref, watch } from "vue";
import { deviceState } from "./device";

// Client-side pagination for tables that render in the page flow (no fixed table
// height). A page holds 30 rows on desktop and 15 on mobile, so a table never mounts
// hundreds of rows and the document stays the only vertical scroller.
export const DESKTOP_PAGE_SIZE = 30;
export const MOBILE_PAGE_SIZE = 15;
export const PAGE_SIZES = [30, 50, 100];

export type PagerState = {
  page: number;
  size: number;
  readonly total: number;
};

export function useClientPager<T>(source: () => readonly T[] | null | undefined, options: { size?: number } = {}) {
  const page = ref(1);
  const size = ref(options.size ?? (deviceState.isMobile ? MOBILE_PAGE_SIZE : DESKTOP_PAGE_SIZE));
  const list = computed<readonly T[]>(() => source() ?? []);
  const total = computed(() => list.value.length);
  const rows = computed<T[]>(() => {
    const start = (page.value - 1) * size.value;
    return list.value.slice(start, start + size.value);
  });

  watch([total, size], () => {
    const last = Math.max(1, Math.ceil(total.value / size.value));
    if (page.value > last) page.value = last;
  });

  return reactive({
    page,
    size,
    total,
    rows,
    reset() {
      page.value = 1;
    },
  });
}
