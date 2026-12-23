<template>
  <div class="fun-page">
    <section class="ops-page-hero">
      <div class="ops-hero-copy">
        <div class="ops-title-row">
          <span class="ops-hero-icon"><el-icon><Present /></el-icon></span>
          <h1>趣味</h1>
        </div>
      </div>
      <GlassTabs v-model="activeTab" class="ops-hero-tabs" :items="TABS" aria-label="趣味工作区" />
      <div class="ops-hero-actions">
        <el-button :loading="panelRef?.loading" @click="panelRef?.load()">
          <el-icon v-if="!panelRef?.loading"><Refresh /></el-icon>
          <span>刷新</span>
        </el-button>
      </div>
    </section>

    <HolidayPanel v-if="activeTab === 'holidays'" ref="panelRef" />
    <AnnualReviewPanel v-if="activeTab === 'annual-review'" ref="panelRef" />
    <SshBannerPanel v-if="activeTab === 'ssh-banner'" ref="panelRef" />
  </div>
</template>

<script setup lang="ts">
import { ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { Present, Refresh } from "@element-plus/icons-vue";
import GlassTabs, { type GlassTabItem } from "../../components/GlassTabs.vue";
import HolidayPanel from "./fun/HolidayPanel.vue";
import AnnualReviewPanel from "./fun/AnnualReviewPanel.vue";
import SshBannerPanel from "./fun/SshBannerPanel.vue";

// A new tab is an entry in TABS and a panel above that exposes load() and loading.
type FunTab = "holidays" | "annual-review" | "ssh-banner";

const TABS: GlassTabItem<FunTab>[] = [
  { key: "holidays", label: "节假日" },
  { key: "annual-review", label: "年度回顾" },
  { key: "ssh-banner", label: "SSH 横幅" },
];

const route = useRoute();
const router = useRouter();
const panelRef = ref<{ load: () => Promise<void>; loading: boolean } | null>(null);
const activeTab = ref<FunTab>(tabFromQuery(route.query.tab));

function tabFromQuery(value: unknown): FunTab {
  const text = String(Array.isArray(value) ? value[0] : value || "");
  return (TABS.find((tab) => tab.key === text) ?? TABS[0]).key;
}

watch(activeTab, (tab) => {
  if (tabFromQuery(route.query.tab) !== tab) void router.replace({ query: { ...route.query, tab } });
});
watch(
  () => route.query.tab,
  (value) => {
    activeTab.value = tabFromQuery(value);
  },
);
</script>

<style scoped>
.fun-page { display: flex; flex-direction: column; gap: 16px; min-width: 0; }
</style>
