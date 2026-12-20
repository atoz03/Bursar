<template>
  <el-card class="status-card">
    <template #header>
      <div class="card-head">
        <strong>全集群巡检<InfoTip :items="rules" :width="380" /></strong>
        <el-input v-model="keyword" class="card-search" clearable placeholder="搜索节点、主机名或版本">
          <template #prefix><el-icon><Search /></el-icon></template>
        </el-input>
      </div>
    </template>
    <el-alert v-if="error" class="card-alert" type="error" show-icon :closable="false" :title="error" />
    <el-table
      v-loading="loading && !nodes.length"
      :data="pager.rows"
      size="small"
      row-key="node_id"
      empty-text="暂无节点"
      @sort-change="onSortChange"
    >
      <el-table-column type="expand" width="36">
        <template #default="{ row }">
          <div class="detail-grid">
            <span><i>Agent 版本</i>{{ row.agent_version || "-" }}</span>
            <span><i>内核</i>{{ row.kernel_version || "-" }}</span>
            <span><i>NVIDIA 驱动</i>{{ row.nvidia_driver_version || "-" }}</span>
            <span><i>诊断上报</i>{{ ageText(row.health_age_sec) }}</span>
            <span><i>时间源</i>{{ row.ntp_source || "-" }}</span>
            <span><i>根分区</i>{{ pctText(row.root_disk_used_pct) }}</span>
            <span><i>应有 GPU</i>{{ row.gpu_expected }} · {{ row.gpu_expected_source === "config" ? "配置固定" : "历史最大" }}</span>
          </div>
          <el-table v-if="row.nfs_mounts.length" :data="row.nfs_mounts" size="small" class="inner-table">
            <el-table-column prop="mountpoint" label="NFS 挂载点" min-width="150" />
            <el-table-column prop="source" label="来源" min-width="220">
              <template #default="{ row: m }">{{ m.source || "-" }}</template>
            </el-table-column>
            <el-table-column label="已挂载" width="80">
              <template #default="{ row: m }">{{ m.mounted ? "是" : "否" }}</template>
            </el-table-column>
            <el-table-column label="延迟" width="100">
              <template #default="{ row: m }">{{ m.latency_ms === null || m.latency_ms === undefined ? "-" : `${m.latency_ms} ms` }}</template>
            </el-table-column>
            <el-table-column label="错误" min-width="140">
              <template #default="{ row: m }">{{ m.error || "-" }}</template>
            </el-table-column>
          </el-table>
        </template>
      </el-table-column>
      <el-table-column label="节点" prop="node_id" min-width="118" sortable="custom">
        <template #default="{ row }">
          <div class="stack">
            <span><span class="online-dot" :class="{ on: row.online }" :title="row.online ? '在线' : '离线'" /><strong>{{ row.node_id }}</strong></span>
            <span class="node-line" :title="nodeLine(row)">{{ nodeLine(row) }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="GPU 实际/应有" prop="gpu_missing" min-width="92" sortable="custom">
        <template #default="{ row }">
          <template v-if="row.gpu_expected > 0 || (row.gpu_reported ?? 0) > 0">
            <span :class="{ emphasis: gpuMissing(row) > 0 }">{{ `${countText(row.gpu_reported)}/${row.gpu_expected}` }}</span>
            <el-button v-if="canResetBaseline(row)" class="inline-action" link type="primary" size="small" @click="resetBaseline(row)">按当前</el-button>
          </template>
          <span v-else class="muted">-</span>
        </template>
      </el-table-column>
      <el-table-column label="ECC" prop="ecc" min-width="58" sortable="custom">
        <template #default="{ row }"><span :class="countClass(eccValue(row))">{{ countText(eccValue(row)) }}</span></template>
      </el-table-column>
      <el-table-column label="最高温度" prop="max_temp" min-width="70" sortable="custom">
        <template #default="{ row }">{{ maxTempValue(row) === null ? "-" : `${Math.round(row.gpu_hw_issues.max_temp_c)}℃` }}</template>
      </el-table-column>
      <el-table-column label="PCIe 降宽" prop="pcie" min-width="72" sortable="custom">
        <template #default="{ row }"><span :class="countClass(pcieValue(row))">{{ countText(pcieValue(row)) }}</span></template>
      </el-table-column>
      <el-table-column label="Xid" prop="xid" min-width="54" sortable="custom">
        <template #default="{ row }"><span :class="countClass(row.gpu_hw_issues.xid_count)">{{ countText(row.gpu_hw_issues.xid_count) }}</span></template>
      </el-table-column>
      <el-table-column label="时钟偏差" prop="clock" min-width="84" sortable="custom">
        <template #default="{ row }">
          <span v-if="row.ntp_synced === false" class="emphasis">未同步</span>
          <span v-else-if="row.clock_offset_ms !== null">{{ offsetText(row.clock_offset_ms) }}</span>
          <span v-else class="muted">-</span>
        </template>
      </el-table-column>
      <el-table-column label="NFS" prop="nfs" min-width="88" sortable="custom">
        <template #default="{ row }">
          <span v-if="!row.nfs_mounts.length" class="muted">-</span>
          <span v-else :class="{ emphasis: row.nfs_unreachable > 0 }">{{ nfsText(row) }}</span>
        </template>
      </el-table-column>
      <el-table-column label="D 状态" prop="d_state_processes" min-width="62" sortable="custom">
        <template #default="{ row }"><span :class="countClass(row.d_state_processes)">{{ countText(row.d_state_processes) }}</span></template>
      </el-table-column>
      <el-table-column label="待补报" prop="pending_reports_count" min-width="62" sortable="custom">
        <template #default="{ row }"><span :class="countClass(row.pending_reports_count)">{{ countText(row.pending_reports_count) }}</span></template>
      </el-table-column>
      <el-table-column label="最高挂载" prop="max_mount_used_pct" min-width="102" sortable="custom">
        <template #default="{ row }">
          <span v-if="row.max_mount_used_pct === null" class="muted">-</span>
          <div v-else class="stack" :title="row.max_mountpoint">
            <span>{{ pctText(row.max_mount_used_pct, 0) }}</span>
            <span class="node-line mono">{{ row.max_mountpoint }}</span>
          </div>
        </template>
      </el-table-column>
    </el-table>
    <TablePager :pager="pager" />
  </el-card>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { ElMessage, ElMessageBox } from "element-plus";
import { Search } from "@element-plus/icons-vue";
import { ApiClient, type ClusterDoctorNode } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { settingsState } from "../../../lib/settingsStore";
import { useClientPager } from "../../../lib/pager";
import { useTableSort } from "../../../lib/tableSort";
import InfoTip from "../../../components/InfoTip.vue";
import TablePager from "../../../components/TablePager.vue";
import { ageText, countText, pctText } from "./statusFormat";

const nodes = ref<ClusterDoctorNode[]>([]);
const alertRules = ref({ consecutive_reports: 2, temperature_c: 90 });
const loading = ref(false);
const error = ref("");
const keyword = ref("");
const lastRefreshAt = ref(0);

const rules = computed(() => [
  `应有 GPU 取该节点上报过的最多卡数（或 controller.yaml 固定值）；连续 ${alertRules.value.consecutive_reports} 次上报少于应有数、出现 ECC 不可纠正错误或温度 ≥${alertRules.value.temperature_c}℃ 时发送 GPU 硬件告警。`,
  "卡被永久移除后，用“按当前”把应有数改为当前上报的卡数。",
  "PCIe 降宽只统计链路宽度低于最大宽度的卡；空闲时链路代数下降是正常节能。",
]);

const client = () => new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });

function gpuMissing(row: ClusterDoctorNode): number {
  if (row.gpu_reported === null || row.gpu_expected <= 0) return 0;
  return Math.max(0, row.gpu_expected - row.gpu_reported);
}

function nodeLine(row: ClusterDoctorNode): string {
  const host = row.hostname && row.hostname !== row.node_id ? row.hostname : "";
  return [host, ageText(row.report_age_sec)].filter((part) => part && part !== "-").join(" · ") || "-";
}

function canResetBaseline(row: ClusterDoctorNode): boolean {
  return row.gpu_expected_source === "observed" && row.gpu_reported !== null && row.gpu_reported < row.gpu_expected;
}

// 旧版 Agent 不上报 ECC / PCIe 字段：没有诊断快照时显示为 -，而不是 0。
function eccValue(row: ClusterDoctorNode): number | null {
  return row.health_reported && row.gpu_reported ? row.gpu_hw_issues.ecc_uncorrected_total : null;
}

function pcieValue(row: ClusterDoctorNode): number | null {
  return row.health_reported && row.gpu_reported ? row.gpu_hw_issues.pcie_degraded_count : null;
}

function maxTempValue(row: ClusterDoctorNode): number | null {
  return row.gpu_reported ? row.gpu_hw_issues.max_temp_c : null;
}

function sortValue(row: ClusterDoctorNode, key: string): number | string | null {
  switch (key) {
    case "node_id":
      return row.node_id;
    case "gpu_missing":
      return row.gpu_reported === null ? null : gpuMissing(row);
    case "ecc":
      return eccValue(row);
    case "max_temp":
      return maxTempValue(row);
    case "pcie":
      return pcieValue(row);
    case "xid":
      return row.gpu_hw_issues.xid_count;
    case "clock":
      return row.clock_offset_ms === null ? null : Math.abs(row.clock_offset_ms);
    case "nfs":
      return row.nfs_mounts.length ? row.nfs_unreachable * 1e6 + (row.nfs_max_latency_ms ?? 0) : null;
    default: {
      const value = (row as unknown as Record<string, unknown>)[key];
      return typeof value === "number" || typeof value === "string" ? value : null;
    }
  }
}

const filtered = computed(() => {
  const q = keyword.value.trim().toLowerCase();
  if (!q) return nodes.value;
  return nodes.value.filter((row) =>
    [row.node_id, row.hostname, row.agent_version, row.kernel_version, row.nvidia_driver_version].join(" ").toLowerCase().includes(q),
  );
});
const sorter = useTableSort(() => filtered.value, sortValue);
const pager = useClientPager(() => sorter.rows.value);
watch([keyword, sorter.key, sorter.order], () => pager.reset());

function onSortChange(payload: { prop: string; order: "ascending" | "descending" | null }) {
  sorter.onSortChange(payload);
}

function countClass(value: unknown): Record<string, boolean> {
  return { emphasis: typeof value === "number" && value > 0, muted: value === null || value === undefined };
}

function offsetText(ms: number): string {
  const abs = Math.abs(ms);
  const sign = ms < 0 ? "-" : "+";
  if (abs >= 1000) return `${sign}${(abs / 1000).toFixed(2)} s`;
  return `${sign}${abs.toFixed(abs >= 10 ? 0 : 2)} ms`;
}

function nfsText(row: ClusterDoctorNode): string {
  const ok = row.nfs_mounts.length - row.nfs_unreachable;
  const latency = row.nfs_max_latency_ms === null ? "" : ` · ${row.nfs_max_latency_ms.toFixed(1)} ms`;
  return `${ok}/${row.nfs_mounts.length}${latency}`;
}

async function load(): Promise<void> {
  if (loading.value) return;
  loading.value = true;
  error.value = "";
  try {
    const resp = await client().adminClusterDoctor();
    nodes.value = resp.nodes || [];
    if (resp.gpu_alert) alertRules.value = resp.gpu_alert;
    lastRefreshAt.value = Date.now();
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    loading.value = false;
  }
}

async function resetBaseline(row: ClusterDoctorNode): Promise<void> {
  try {
    await ElMessageBox.confirm(`将 ${row.node_id} 的应有 GPU 数改为当前上报的 ${row.gpu_reported} 张？`, "按当前卡数", {
      type: "warning",
      confirmButtonText: "确认",
      cancelButtonText: "取消",
    });
  } catch {
    return;
  }
  try {
    const resp = await client().adminClusterDoctorGPUBaseline(row.node_id);
    ElMessage.success(`${resp.node_id} 应有 GPU 数已改为 ${resp.gpu_expected}`);
    await load();
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  }
}

onMounted(() => {
  void load();
});

defineExpose({ load, loading, lastRefreshAt });
</script>

<style scoped src="./statusPanel.css"></style>
