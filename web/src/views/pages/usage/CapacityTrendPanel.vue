<template>
  <div class="capacity">
    <div class="capacity-bar">
      <el-radio-group v-model="days" aria-label="统计区间">
        <el-radio-button :value="7">近 7 天</el-radio-button>
        <el-radio-button :value="30">近 30 天</el-radio-button>
      </el-radio-group>
      <div v-if="report?.days" class="capacity-meta">
        <span>{{ `${report.from} 至 ${report.to}` }}</span>
        <span>{{ `${report.days} 天` }}</span>
        <span>{{ `${report.summary.node_count} 个节点` }}</span>
        <span>{{ `${report.summary.gpu_count} 张 GPU` }}</span>
      </div>
      <InfoTip :items="rules" :width="380" />
      <el-button class="capacity-export" :loading="exporting" :disabled="!report?.days" @click="exportCSV">
        <el-icon><Download /></el-icon>
        导出 CSV
      </el-button>
    </div>

    <el-alert v-if="error" type="error" show-icon :closable="false" :title="error" />
    <el-skeleton v-if="!report && loading" animated :rows="8" />
    <el-empty v-else-if="report && !report.days" description="尚无按天汇总数据" />

    <div v-else-if="report" class="capacity-body" :class="{ 'is-refreshing': loading }">
      <section class="ops-metric-grid">
        <article class="ops-metric-card ops-tone-violet">
          <span>GPU 利用率</span>
          <strong>{{ pctText(report.summary.utilization_pct) }}</strong>
        </article>
        <article class="ops-metric-card ops-tone-blue">
          <span>占用卡时 / 容量</span>
          <strong>{{ hoursText(report.summary.active_gpu_hours, 0) }}<small>/ {{ hoursText(report.summary.capacity_gpu_hours, 0) }}</small></strong>
        </article>
        <article class="ops-metric-card ops-tone-green">
          <span>活跃用户</span>
          <strong>{{ report.summary.active_users }}</strong>
        </article>
        <article class="ops-metric-card ops-tone-amber">
          <span>积分消耗</span>
          <strong>{{ pointsText(report.summary.points_consumed) }}</strong>
        </article>
      </section>

      <el-card class="status-card">
        <template #header>
          <div class="card-head">
            <strong>逐日利用率</strong>
            <GlassTabs v-model="dailyView" size="small" :items="dailyViews" aria-label="逐日视图" />
          </div>
        </template>
        <DailyUtilizationChart v-if="dailyView === 'chart'" :rows="report.daily" />
        <template v-else>
          <el-table :data="dayPager.rows" size="small" row-key="date" :default-sort="{ prop: 'date', order: 'descending' }" @sort-change="daySorter.onSortChange">
            <el-table-column label="日期" prop="date" min-width="110" sortable="custom" />
            <el-table-column label="利用率" prop="utilization_pct" min-width="170" sortable="custom">
              <template #default="{ row }"><UtilizationCell :value="row.utilization_pct" /></template>
            </el-table-column>
            <el-table-column label="占用卡时" prop="active_gpu_hours" min-width="110" sortable="custom" align="right">
              <template #default="{ row }">{{ hoursText(row.active_gpu_hours) }}</template>
            </el-table-column>
            <el-table-column label="容量" prop="capacity_gpu_hours" min-width="100" align="right">
              <template #default="{ row }">{{ hoursText(row.capacity_gpu_hours, 0) }}</template>
            </el-table-column>
            <el-table-column label="活跃用户" prop="active_users" min-width="100" sortable="custom" align="right" />
            <el-table-column label="积分消耗" prop="points_consumed" min-width="110" sortable="custom" align="right">
              <template #default="{ row }">{{ pointsText(row.points_consumed) }}</template>
            </el-table-column>
          </el-table>
          <TablePager :pager="dayPager" />
        </template>
      </el-card>

      <el-card class="status-card">
        <template #header>
          <div class="card-head"><strong>GPU 型号<span class="card-count">{{ report.by_model.length }}</span></strong></div>
        </template>
        <el-table
          :data="modelPager.rows"
          size="small"
          row-key="gpu_model"
          empty-text="没有 GPU 节点"
          :default-sort="{ prop: 'utilization_pct', order: 'descending' }"
          @sort-change="modelSorter.onSortChange"
        >
          <el-table-column label="型号" prop="gpu_model" min-width="190" sortable="custom">
            <template #default="{ row }"><strong translate="no">{{ row.gpu_model || "-" }}</strong></template>
          </el-table-column>
          <el-table-column label="节点数" prop="node_count" min-width="86" sortable="custom" align="right" />
          <el-table-column label="GPU 数" prop="gpu_count" min-width="90" sortable="custom" align="right" />
          <el-table-column label="利用率" prop="utilization_pct" min-width="170" sortable="custom">
            <template #default="{ row }"><UtilizationCell :value="row.utilization_pct" /></template>
          </el-table-column>
          <el-table-column label="占用卡时" prop="active_gpu_hours" min-width="106" sortable="custom" align="right">
            <template #default="{ row }">{{ hoursText(row.active_gpu_hours) }}</template>
          </el-table-column>
          <el-table-column label="容量" prop="capacity_gpu_hours" min-width="96" sortable="custom" align="right">
            <template #default="{ row }">{{ hoursText(row.capacity_gpu_hours, 0) }}</template>
          </el-table-column>
          <el-table-column label="积分消耗" prop="points_consumed" min-width="110" sortable="custom" align="right">
            <template #default="{ row }">{{ pointsText(row.points_consumed) }}</template>
          </el-table-column>
        </el-table>
        <TablePager :pager="modelPager" />
      </el-card>

      <el-card class="status-card">
        <template #header>
          <div class="card-head"><strong>节点<span class="card-count">{{ report.by_node.length }}</span></strong></div>
        </template>
        <el-table
          :data="nodePager.rows"
          size="small"
          row-key="node_id"
          empty-text="暂无节点"
          :default-sort="{ prop: 'utilization_pct', order: 'descending' }"
          @sort-change="nodeSorter.onSortChange"
        >
          <el-table-column label="节点" prop="node_id" min-width="112" sortable="custom">
            <template #default="{ row }">
              <div class="stack">
                <strong>{{ row.node_id }}</strong>
                <span v-if="row.node_name && row.node_name !== row.node_id" class="node-line" :title="row.node_name" translate="no">{{ row.node_name }}</span>
              </div>
            </template>
          </el-table-column>
          <el-table-column label="GPU" prop="gpu_count" min-width="152" sortable="custom">
            <template #default="{ row }">
              <span v-if="row.gpu_count" class="gpu-cell" :title="row.gpu_model" translate="no">{{ `${shortGPUModel(row.gpu_model) || "GPU"} × ${row.gpu_count}` }}</span>
              <span v-else class="muted">-</span>
            </template>
          </el-table-column>
          <el-table-column label="利用率" prop="utilization_pct" min-width="142" sortable="custom">
            <template #default="{ row }"><UtilizationCell :value="row.utilization_pct" /></template>
          </el-table-column>
          <el-table-column label="占用卡时" prop="active_gpu_hours" min-width="112" sortable="custom" align="right">
            <template #default="{ row }">{{ hoursText(row.active_gpu_hours) }}</template>
          </el-table-column>
          <el-table-column label="容量" prop="capacity_gpu_hours" min-width="102" sortable="custom" align="right">
            <template #default="{ row }">{{ row.capacity_gpu_hours ? hoursText(row.capacity_gpu_hours, 0) : "-" }}</template>
          </el-table-column>
          <el-table-column label="单日峰值" prop="peak_gpu_hours" min-width="122" sortable="custom" align="right">
            <template #default="{ row }">
              <template v-if="row.peak_day">{{ hoursText(row.peak_gpu_hours) }}<span class="sub">{{ row.peak_day.slice(5) }}</span></template>
              <span v-else class="muted">-</span>
            </template>
          </el-table-column>
          <el-table-column label="活跃用户" prop="active_users" min-width="98" sortable="custom" align="right" />
          <el-table-column label="积分消耗" prop="points_consumed" min-width="104" sortable="custom" align="right">
            <template #default="{ row }">{{ pointsText(row.points_consumed) }}</template>
          </el-table-column>
        </el-table>
        <TablePager :pager="nodePager" />
      </el-card>
    </div>
  </div>
</template>

<script setup lang="ts">
import { onMounted, ref, watch } from "vue";
import { ElMessage } from "element-plus";
import { Download } from "@element-plus/icons-vue";
import { ApiClient, type CapacityTrendResp } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { settingsState } from "../../../lib/settingsStore";
import { useClientPager } from "../../../lib/pager";
import { useTableSort, type TableSortValue } from "../../../lib/tableSort";
import { saveBlob } from "../../../lib/download";
import { shortGPUModel } from "../../../lib/gpuModel";
import GlassTabs, { type GlassTabItem } from "../../../components/GlassTabs.vue";
import InfoTip from "../../../components/InfoTip.vue";
import TablePager from "../../../components/TablePager.vue";
import { pctText } from "../status/statusFormat";
import DailyUtilizationChart from "./DailyUtilizationChart.vue";
import UtilizationCell from "./UtilizationCell.vue";
import { hoursText, pointsText } from "./capacityFormat";

const rules = [
  "占用卡时：一张卡上有计算进程的时长，同一张卡上有多个进程也只计一次，因此与月度账单的 GPU 进程小时不同。",
  "容量 = 节点当前 GPU 数 × 24 小时 × 天数。只统计已过完的自然日（北京时间），不含今天。",
  "活跃用户是区间内有用量记录的计费账号，包含未绑定的本地账号；积分消耗包含 CPU 部分。",
];

type DailyView = "chart" | "table";
const dailyViews: GlassTabItem<DailyView>[] = [
  { key: "chart", label: "图表" },
  { key: "table", label: "明细" },
];

const days = ref<7 | 30>(7);
const dailyView = ref<DailyView>("chart");
const report = ref<CapacityTrendResp | null>(null);
const loading = ref(false);
const exporting = ref(false);
const error = ref("");

function sortValue(row: object, key: string): TableSortValue {
  return (row as Record<string, TableSortValue>)[key];
}

const daySorter = useTableSort(() => report.value?.daily, sortValue, { key: "date", order: "descending" });
const modelSorter = useTableSort(() => report.value?.by_model, sortValue, { key: "utilization_pct", order: "descending" });
const nodeSorter = useTableSort(() => report.value?.by_node, sortValue, { key: "utilization_pct", order: "descending" });
const dayPager = useClientPager(() => daySorter.rows.value);
const modelPager = useClientPager(() => modelSorter.rows.value);
const nodePager = useClientPager(() => nodeSorter.rows.value);
watch([daySorter.key, daySorter.order], () => dayPager.reset());
watch([modelSorter.key, modelSorter.order], () => modelPager.reset());
watch([nodeSorter.key, nodeSorter.order], () => nodePager.reset());

const client = () => new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });

let requestSeq = 0;
async function load(): Promise<void> {
  const seq = ++requestSeq;
  loading.value = true;
  error.value = "";
  try {
    const resp = await client().adminCapacityTrend(days.value);
    if (seq === requestSeq) report.value = resp;
  } catch (e: any) {
    if (seq === requestSeq) error.value = e?.message ?? String(e);
  } finally {
    if (seq === requestSeq) loading.value = false;
  }
}

async function exportCSV(): Promise<void> {
  if (!report.value) return;
  exporting.value = true;
  try {
    const { from, to, requested_days } = report.value;
    saveBlob(await client().adminExportCapacityTrendCSV(requested_days), `capacity_${from}_${to}.csv`);
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    exporting.value = false;
  }
}

watch(days, () => void load());
onMounted(() => void load());

defineExpose({ load, loading });
</script>

<style scoped src="../status/statusPanel.css"></style>
<style scoped>
.capacity, .capacity-body { display: flex; flex-direction: column; gap: 14px; min-width: 0; }
.capacity-body { transition: opacity .18s ease; }
.capacity-body.is-refreshing { opacity: .55; }
.capacity-body .status-card + .status-card { margin-top: 0; }
.capacity-bar { display: flex; align-items: center; gap: 8px 14px; flex-wrap: wrap; }
.capacity-meta { display: flex; flex-wrap: wrap; gap: 2px 14px; color: #64748b; font-size: 12.5px; font-variant-numeric: tabular-nums; }
.capacity-export { margin-left: auto; }
.gpu-cell { white-space: nowrap; }
</style>
