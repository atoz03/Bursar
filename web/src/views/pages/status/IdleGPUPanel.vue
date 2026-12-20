<template>
  <el-card class="status-card">
    <template #header>
      <div class="card-head">
        <strong>空转 GPU<span class="card-count">{{ processes.length }}</span><InfoTip :items="rules" :width="360" /></strong>
        <el-input v-model="keyword" class="card-search" clearable placeholder="搜索节点、账号或命令">
          <template #prefix><el-icon><Search /></el-icon></template>
        </el-input>
      </div>
    </template>
    <el-alert v-if="error" class="card-alert" type="error" show-icon :closable="false" :title="error" />
    <el-empty v-if="!config.enabled && lastRefreshAt" description="空转跟踪已关闭" />
    <template v-else>
      <el-table
        v-loading="loading && !processes.length"
        :data="pager.rows"
        size="small"
        :row-key="rowKey"
        empty-text="当前没有空转的 GPU 进程"
        :default-sort="{ prop: 'idle_minutes', order: 'descending' }"
        @sort-change="sorter.onSortChange"
      >
        <el-table-column label="节点" prop="node_id" min-width="78" sortable="custom">
          <template #default="{ row }"><strong>{{ row.node_id }}</strong></template>
        </el-table-column>
        <el-table-column label="GPU" prop="gpu_index" min-width="56" sortable="custom">
          <template #default="{ row }"><span :title="row.gpu_name">{{ row.gpu_index }}</span></template>
        </el-table-column>
        <el-table-column label="本地账号" prop="username" min-width="92" sortable="custom" />
        <el-table-column label="平台账号" prop="platform_username" min-width="96" sortable="custom">
          <template #default="{ row }">
            <span v-if="row.platform_username">{{ row.platform_username }}</span>
            <span v-else class="muted">-</span>
          </template>
        </el-table-column>
        <el-table-column label="PID" prop="pid" min-width="66" sortable="custom" />
        <el-table-column label="显存" prop="memory_mb" min-width="76" sortable="custom">
          <template #default="{ row }">{{ mibText(row.memory_mb) }}</template>
        </el-table-column>
        <el-table-column label="GPU 利用率" prop="gpu_util_pct" min-width="76" sortable="custom">
          <template #default="{ row }">{{ `${Math.round(row.gpu_util_pct)}%` }}</template>
        </el-table-column>
        <el-table-column label="空转时长" prop="idle_minutes" min-width="92" sortable="custom">
          <template #default="{ row }">
            <span :title="`${formatServerDateTime(row.idle_since)} 起`">{{ minutesText(row.idle_minutes) }}</span>
          </template>
        </el-table-column>
        <el-table-column label="命令" prop="command" min-width="156" show-overflow-tooltip>
          <template #default="{ row }"><span class="mono">{{ row.command || "-" }}</span></template>
        </el-table-column>
        <el-table-column label="通知" prop="reminded_at" min-width="112" sortable="custom">
          <template #default="{ row }">
            <div v-if="row.reminded_at || row.escalated_at" class="stack">
              <span v-if="row.reminded_at">{{ `提醒 ${shortTime(row.reminded_at)}` }}</span>
              <span v-if="row.escalated_at">{{ `升级 ${shortTime(row.escalated_at)}` }}</span>
            </div>
            <span v-else class="muted">-</span>
          </template>
        </el-table-column>
      </el-table>
      <TablePager :pager="pager" />
    </template>
  </el-card>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { Search } from "@element-plus/icons-vue";
import { ApiClient, type GPUIdleProcess, type GPUIdleProcessesResp } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { settingsState } from "../../../lib/settingsStore";
import { useClientPager } from "../../../lib/pager";
import { useTableSort } from "../../../lib/tableSort";
import { formatServerDateTime, toServerEpochMs } from "../../../lib/time";
import InfoTip from "../../../components/InfoTip.vue";
import TablePager from "../../../components/TablePager.vue";
import { mibText, minutesText } from "./statusFormat";

const processes = ref<GPUIdleProcess[]>([]);
const config = ref<GPUIdleProcessesResp["config"]>({
  enabled: true,
  min_memory_mb: 2048,
  max_util_percent: 5,
  idle_minutes: 120,
  escalate_minutes: 240,
});
const loading = ref(false);
const error = ref("");
const keyword = ref("");
const lastRefreshAt = ref(0);

const rules = computed(() => [
  `进程在某张卡上占用显存 ≥${config.value.min_memory_mb} MiB，且这张卡利用率 ≤${config.value.max_util_percent}% 时开始计时；利用率回升、显存释放或进程退出即清零。`,
  `满 ${config.value.idle_minutes} 分钟提醒绑定的平台用户（同一进程 12 小时一次），满 ${config.value.escalate_minutes} 分钟通知管理员（24 小时一次）。`,
  "平台只提醒，不会结束进程。控制器重启后重新计时。",
]);

function rowKey(row: GPUIdleProcess): string {
  return `${row.node_id}|${row.gpu_index}|${row.pid}|${row.username}`;
}

function shortTime(value: string): string {
  const text = formatServerDateTime(value);
  return text.length >= 16 ? text.slice(5, 16) : text;
}

const filtered = computed(() => {
  const q = keyword.value.trim().toLowerCase();
  if (!q) return processes.value;
  return processes.value.filter((row) =>
    [row.node_id, row.username, row.platform_username, row.command, String(row.pid)].join(" ").toLowerCase().includes(q),
  );
});
const sorter = useTableSort(
  () => filtered.value,
  (row, key) => {
    if (key === "reminded_at") {
      const ms = toServerEpochMs(row.escalated_at || row.reminded_at);
      return Number.isFinite(ms) ? ms : null;
    }
    const value = (row as unknown as Record<string, unknown>)[key];
    return typeof value === "number" || typeof value === "string" ? value : null;
  },
  { key: "idle_minutes", order: "descending" },
);
const pager = useClientPager(() => sorter.rows.value);
watch([keyword, sorter.key, sorter.order], () => pager.reset());

async function load(): Promise<void> {
  if (loading.value) return;
  loading.value = true;
  error.value = "";
  try {
    const client = new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
    const resp = await client.adminGPUIdleProcesses();
    processes.value = resp.processes || [];
    if (resp.config) config.value = resp.config;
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
