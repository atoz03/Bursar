import { computed, ref } from "vue";

export type TableSortOrder = "ascending" | "descending" | null;
export type TableSortValue = number | string | null | undefined;

// Whole-list sorting for paged tables: el-table columns use sortable="custom" and this
// sorts the full source before useClientPager slices it, so a sort is never limited to
// the visible page. Missing values (null / undefined / NaN) always sort last.
export function useTableSort<T>(
  source: () => readonly T[] | null | undefined,
  valueOf: (row: T, key: string) => TableSortValue,
  initial: { key: string; order: TableSortOrder } = { key: "", order: null },
) {
  const key = ref(initial.key);
  const order = ref<TableSortOrder>(initial.order);

  const rows = computed<T[]>(() => {
    const list = [...(source() ?? [])];
    if (!key.value || !order.value) return list;
    const direction = order.value === "ascending" ? 1 : -1;
    const missing = (v: TableSortValue) => v === null || v === undefined || (typeof v === "number" && !Number.isFinite(v)) || v === "";
    return list
      .map((row, index) => ({ row, index, value: valueOf(row, key.value) }))
      .sort((a, b) => {
        const am = missing(a.value);
        const bm = missing(b.value);
        if (am || bm) return am === bm ? a.index - b.index : am ? 1 : -1;
        const delta =
          typeof a.value === "number" && typeof b.value === "number"
            ? a.value - b.value
            : String(a.value).localeCompare(String(b.value), undefined, { numeric: true });
        return delta !== 0 ? delta * direction : a.index - b.index;
      })
      .map((entry) => entry.row);
  });

  function onSortChange({ prop, order: next }: { prop: string; order: TableSortOrder }) {
    key.value = next ? prop : "";
    order.value = next;
  }

  return { rows, key, order, onSortChange };
}
