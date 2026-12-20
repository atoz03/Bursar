<template>
  <el-alert v-if="error" class="card-alert" type="error" show-icon :closable="false" :title="error" />
  <el-card class="status-card">
    <template #header>
      <div class="card-head">
        <strong>挂载点<span class="card-count">{{ mounts.length }}</span><InfoTip :items="mountRules" :width="340" /></strong>
        <el-input v-model="mountKeyword" class="card-search" clearable placeholder="搜索节点或挂载点">
          <template #prefix><el-icon><Search /></el-icon></template>
        </el-input>
      </div>
    </template>
    <el-table
      v-loading="loading && !mounts.length"
      :data="mountPager.rows"
      size="small"
      :row-key="mountRowKey"
      empty-text="暂无挂载数据"
      :default-sort="{ prop: 'used_pct', order: 'descending' }"
      @sort-change="mountSorter.onSortChange"
    >
      <el-table-column label="节点" prop="node_id" min-width="104" sortable="custom">
        <template #default="{ row }">
          <div class="stack">
            <span><span class="online-dot" :class="{ on: row.online }" :title="row.online ? '在线' : '离线'" /><strong>{{ row.node_id }}</strong></span>
            <span v-if="row.hostname && row.hostname !== row.node_id" class="node-line">{{ row.hostname }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="挂载点" prop="mountpoint" min-width="150" sortable="custom">
        <template #default="{ row }">
          <div class="stack">
            <span class="mono">{{ row.mountpoint }}</span>
            <span v-if="row.device" class="sub mono">{{ row.device }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="类型" prop="fstype" min-width="64">
        <template #default="{ row }">{{ row.fstype || "-" }}</template>
      </el-table-column>
      <el-table-column label="使用率" prop="used_pct" min-width="150" sortable="custom">
        <template #default="{ row }">
          <div class="usage-cell">
            <span class="usage-track"><i :style="{ width: `${Math.min(100, Math.max(0, row.used_pct))}%` }" /></span>
            <b>{{ pctText(row.used_pct) }}</b>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="已用" prop="used_gb" min-width="78" sortable="custom">
        <template #default="{ row }">{{ gbText(row.used_gb) }}</template>
      </el-table-column>
      <el-table-column label="可用" prop="avail_gb" min-width="78" sortable="custom">
        <template #default="{ row }">{{ gbText(row.avail_gb) }}</template>
      </el-table-column>
      <el-table-column label="总量" prop="total_gb" min-width="78" sortable="custom">
        <template #default="{ row }">{{ gbText(row.total_gb) }}</template>
      </el-table-column>
      <el-table-column label="inode" prop="inodes_used_pct" min-width="66" sortable="custom">
        <template #default="{ row }">{{ pctText(row.inodes_used_pct, 0) }}</template>
      </el-table-column>
      <el-table-column label="上报" prop="report_age_sec" min-width="84" sortable="custom">
        <template #default="{ row }"><span :class="{ muted: !row.online }">{{ ageText(row.report_age_sec) }}</span></template>
      </el-table-column>
    </el-table>
    <TablePager :pager="mountPager" />
  </el-card>

  <el-card class="status-card">
    <template #header>
      <div class="card-head">
        <strong>用户用量<span class="card-count">{{ users.length }}</span><InfoTip :items="userRules" :width="340" /></strong>
        <el-input v-model="userKeyword" class="card-search" clearable placeholder="搜索平台账号或本地账号">
          <template #prefix><el-icon><Search /></el-icon></template>
        </el-input>
      </div>
    </template>
    <el-table
      v-loading="loading && !users.length"
      :data="userPager.rows"
      size="small"
      row-key="key"
      empty-text="暂无用户用量"
      @sort-change="userSorter.onSortChange"
    >
      <el-table-column type="expand" width="36">
        <template #default="{ row }">
          <el-table :data="row.nodes" size="small" class="inner-table">
            <el-table-column prop="node_id" label="节点" min-width="100" />
            <el-table-column prop="local_username" label="本地账号" min-width="120" />
            <el-table-column label="家目录" min-width="90">
              <template #default="{ row: n }">{{ gbText(n.home_used_gb) }}</template>
            </el-table-column>
            <el-table-column label="配额用量" min-width="90">
              <template #default="{ row: n }">{{ n.quota_mounts.length ? gbText(n.quota_used_gb) : "-" }}</template>
            </el-table-column>
            <el-table-column label="配额挂载点" min-width="160">
              <template #default="{ row: n }"><span class="mono">{{ n.quota_mounts.join(", ") || "-" }}</span></template>
            </el-table-column>
          </el-table>
        </template>
      </el-table-column>
      <el-table-column label="平台账号" prop="platform_username" min-width="130" sortable="custom">
        <template #default="{ row }">
          <strong v-if="row.platform_username">{{ row.platform_username }}</strong>
          <span v-else class="muted">-</span>
        </template>
      </el-table-column>
      <el-table-column label="本地账号" prop="local" min-width="170">
        <template #default="{ row }">{{ row.local_usernames.join(", ") }}</template>
      </el-table-column>
      <el-table-column label="节点数" prop="node_count" min-width="78" sortable="custom" />
      <el-table-column label="家目录" prop="home_used_gb" min-width="96" sortable="custom">
        <template #default="{ row }">{{ gbText(row.home_used_gb) }}</template>
      </el-table-column>
      <el-table-column label="配额用量" prop="quota_used_gb" min-width="96" sortable="custom">
        <template #default="{ row }">{{ hasQuota(row) ? gbText(row.quota_used_gb) : "-" }}</template>
      </el-table-column>
    </el-table>
    <TablePager :pager="userPager" />
  </el-card>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { Search } from "@element-plus/icons-vue";
import { ApiClient, type StorageMountRow, type StorageUserRow } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { settingsState } from "../../../lib/settingsStore";
import { useClientPager } from "../../../lib/pager";
import { useTableSort } from "../../../lib/tableSort";
import InfoTip from "../../../components/InfoTip.vue";
import TablePager from "../../../components/TablePager.vue";
import { ageText, gbText, pctText } from "./statusFormat";

const mounts = ref<StorageMountRow[]>([]);
const users = ref<StorageUserRow[]>([]);
const thresholds = ref({ warn: 85, critical: 95 });
const loading = ref(false);
const error = ref("");
const mountKeyword = ref("");
const userKeyword = ref("");
const lastRefreshAt = ref(0);

const mountRules = computed(() => [
  `本地挂载使用率 ≥${thresholds.value.warn}% 发送预警、≥${thresholds.value.critical}% 发送严重通知，同一挂载点每级每天一次。`,
]);
const userRules = [
  "家目录为节点上 du /home/<账号> 的结果（每 15 分钟采集）；配额用量来自磁盘配额。两列分别统计，不相加。",
  "已绑定的本地账号按平台账号合并，未绑定的按本地账号单独列出。",
];

function mountRowKey(row: StorageMountRow): string {
  return `${row.node_id}|${row.mountpoint}`;
}

function hasQuota(row: StorageUserRow): boolean {
  return row.nodes.some((n) => n.quota_mounts.length > 0);
}

const filteredMounts = computed(() => {
  const q = mountKeyword.value.trim().toLowerCase();
  if (!q) return mounts.value;
  return mounts.value.filter((row) => [row.node_id, row.hostname, row.mountpoint, row.device].join(" ").toLowerCase().includes(q));
});
const mountSorter = useTableSort(
  () => filteredMounts.value,
  (row, key) => {
    const value = (row as unknown as Record<string, unknown>)[key];
    return typeof value === "number" || typeof value === "string" ? value : null;
  },
  { key: "used_pct", order: "descending" },
);
const mountPager = useClientPager(() => mountSorter.rows.value);

const filteredUsers = computed(() => {
  const q = userKeyword.value.trim().toLowerCase();
  if (!q) return users.value;
  return users.value.filter((row) => [row.platform_username, ...row.local_usernames].join(" ").toLowerCase().includes(q));
});
const userSorter = useTableSort(
  () => filteredUsers.value,
  (row, key) => {
    if (key === "quota_used_gb") return hasQuota(row) ? row.quota_used_gb : null;
    const value = (row as unknown as Record<string, unknown>)[key];
    return typeof value === "number" || typeof value === "string" ? value : null;
  },
);
const userPager = useClientPager(() => userSorter.rows.value);

watch([mountKeyword, mountSorter.key, mountSorter.order], () => mountPager.reset());
watch([userKeyword, userSorter.key, userSorter.order], () => userPager.reset());

async function load(): Promise<void> {
  if (loading.value) return;
  loading.value = true;
  error.value = "";
  try {
    const client = new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
    const resp = await client.adminStorageOverview();
    mounts.value = resp.mounts || [];
    users.value = resp.users || [];
    thresholds.value = { warn: resp.warn_percent, critical: resp.critical_percent };
    lastRefreshAt.value = Date.now();
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    loading.value = false;
  }
}

onMounted(() => {
  void load();
});

defineExpose({ load, loading, lastRefreshAt });
</script>

<style scoped src="./statusPanel.css"></style>
