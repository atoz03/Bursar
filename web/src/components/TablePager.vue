<template>
  <div v-if="pager.total > pageSizes[0]" class="ops-table-pager">
    <el-pagination
      v-model:current-page="pager.page"
      v-model:page-size="pager.size"
      :total="pager.total"
      :page-sizes="pageSizes"
      :layout="compact ? 'prev, pager, next' : 'total, sizes, prev, pager, next'"
      :size="compact ? 'small' : 'default'"
      :pager-count="compact ? 5 : 7"
      background
    />
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { deviceState } from "../lib/device";
import { PAGE_SIZES, type PagerState } from "../lib/pager";

const props = defineProps<{ pager: PagerState }>();

const compact = computed(() => deviceState.isMobile);
// A pager may start below the shared sizes (e.g. 10 rows in a summary card); keep that
// starting size selectable next to the shared ones.
const initialSize = props.pager.size;
const pageSizes = PAGE_SIZES.includes(initialSize) ? PAGE_SIZES : [initialSize, ...PAGE_SIZES].sort((a, b) => a - b);
</script>

<style scoped>
.ops-table-pager {
  display: flex;
  justify-content: flex-end;
  margin-top: 12px;
}
html.is-mobile-ui .ops-table-pager {
  justify-content: center;
}
</style>
