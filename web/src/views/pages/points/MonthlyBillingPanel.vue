<template>
  <el-card class="billing-card">
    <template #header>
      <div class="billing-head">
        <div class="billing-title">
          <span class="billing-icon"><el-icon><Tickets /></el-icon></span>
          <span>月度账单</span>
          <InfoTip :items="rules" :width="380" />
        </div>
        <div class="billing-actions">
          <el-date-picker
            v-model="month"
            class="month-picker"
            type="month"
            value-format="YYYY-MM"
            format="YYYY-MM"
            :clearable="false"
            :disabled-date="isFutureMonth"
            placeholder="选择月份"
          />
          <el-input v-model="keyword" class="billing-search" clearable placeholder="搜索用户名、姓名或学号">
            <template #prefix><el-icon><Search /></el-icon></template>
          </el-input>
          <el-button :loading="exporting" :disabled="!report" @click="exportCSV">
            <el-icon><Download /></el-icon>
            导出 CSV
          </el-button>
        </div>
      </div>
    </template>

    <el-alert v-if="error" class="billing-alert" type="error" show-icon :closable="false" :title="error" />
    <div v-if="report" class="billing-meta">
      <span>{{ `${report.from} 至 ${report.to}` }}</span>
      <span>{{ `账号 ${report.totals.users}` }}</span>
      <span>{{ `有用量 ${report.totals.active_users}` }}</span>
      <span>{{ `GPU 进程 ${fmtHours(report.totals.gpu_hours)} 小时` }}</span>
      <span>{{ `已用 ${fmtPoints(report.totals.points_spent)}` }}</span>
      <span>{{ `追加发放 ${fmtPoints(report.totals.points_granted)}` }}</span>
    </div>

    <el-table
      v-loading="loading && !rows.length"
      :data="pager.rows"
      size="small"
      row-key="username"
      empty-text="该月份没有账单数据"
      :default-sort="{ prop: 'points_spent', order: 'descending' }"
      @sort-change="sorter.onSortChange"
    >
      <el-table-column label="用户" prop="username" min-width="132" sortable="custom">
        <template #default="{ row }">
          <div class="stack">
            <strong>{{ row.username }}</strong>
            <span class="line">{{ [row.real_name, row.student_id].filter(Boolean).join(" · ") || roleText(row.role) }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="GPU 进程小时" prop="gpu_hours" min-width="112" sortable="custom" align="right">
        <template #default="{ row }">{{ fmtHours(row.gpu_hours) }}</template>
      </el-table-column>
      <el-table-column label="已用积分" prop="points_spent" min-width="92" sortable="custom" align="right">
        <template #default="{ row }">{{ fmtPoints(row.points_spent) }}</template>
      </el-table-column>
      <el-table-column label="月度额度" prop="monthly_grant" min-width="86" sortable="custom" align="right">
        <template #default="{ row }"><span :class="{ muted: !row.monthly_grant }">{{ row.monthly_grant ? fmtPoints(row.monthly_grant) : "-" }}</span></template>
      </el-table-column>
      <el-table-column label="已用比例" prop="spent_ratio" min-width="92" sortable="custom" align="right">
        <template #default="{ row }">
          <span v-if="row.spent_ratio === null" class="muted">-</span>
          <span v-else :class="{ emphasis: overBudget(row) }">{{ `${(row.spent_ratio * 100).toFixed(1)}%` }}</span>
        </template>
      </el-table-column>
      <el-table-column label="追加发放" prop="points_granted" min-width="86" sortable="custom" align="right">
        <template #default="{ row }"><span :class="{ muted: !row.points_granted }">{{ row.points_granted ? fmtPoints(row.points_granted) : "-" }}</span></template>
      </el-table-column>
      <el-table-column label="当前余额" prop="current_balance" min-width="92" sortable="custom" align="right">
        <template #default="{ row }"><span :class="{ negative: row.current_balance < 0 }">{{ fmtPoints(row.current_balance) }}</span></template>
      </el-table-column>
      <el-table-column label="专属余额" prop="exclusive_balance" min-width="86" sortable="custom" align="right">
        <template #default="{ row }"><span :class="{ muted: !row.exclusive_balance }">{{ row.exclusive_balance ? fmtPoints(row.exclusive_balance) : "-" }}</span></template>
      </el-table-column>
      <el-table-column label="主要节点类型" prop="top_node_type" min-width="146" sortable="custom">
        <template #default="{ row }">
          <span v-if="row.top_node_type" class="line-strong" :title="`${row.node_count} 个节点`">{{ row.top_node_type }}</span>
          <span v-else class="muted">-</span>
        </template>
      </el-table-column>
    </el-table>
    <TablePager :pager="pager" />
  </el-card>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { ElMessage } from "element-plus";
import { Download, Search, Tickets } from "@element-plus/icons-vue";
import { ApiClient, type MonthlyBillingResp, type MonthlyBillingRow } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { settingsState } from "../../../lib/settingsStore";
import { useClientPager } from "../../../lib/pager";
import { useTableSort } from "../../../lib/tableSort";
import { getServerTodayDateText } from "../../../lib/time";
import { saveBlob } from "../../../lib/download";
import InfoTip from "../../../components/InfoTip.vue";
import TablePager from "../../../components/TablePager.vue";

const month = ref(getServerTodayDateText().slice(0, 7));
const keyword = ref("");
const report = ref<MonthlyBillingResp | null>(null);
const loading = ref(false);
const exporting = ref(false);
const error = ref("");

const rules = computed(() => {
  const items = [
    "GPU 进程小时与已用积分来自按天用量汇总，按北京时间自然月统计；GPU 进程小时按进程计，一个进程占多张卡只算一次。",
    "月度额度按当前配置计算：特殊规则优先，其次按学号类别；只有普通用户有月度额度。",
    "追加发放是本月积分记录中金额为正、且不是月初重置或结转的条目之和；当前余额为通用 + 结转 + 充值，与所选月份无关。",
  ];
  const ratio = report.value?.budget_alert_ratio;
  items.push(
    ratio
      ? `本月已用达到月度额度的 ${Math.round(ratio * 1000) / 10}% 时，向订阅了“月度预算预警”的用户发送一次提醒。`
      : "月度预算预警已关闭（budget_alert_ratio ≤ 0）。",
  );
  return items;
});

const client = () => new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });

const rows = computed<MonthlyBillingRow[]>(() => {
  const list = report.value?.rows ?? [];
  const q = keyword.value.trim().toLowerCase();
  if (!q) return list;
  return list.filter((r) => [r.username, r.real_name, r.student_id, r.top_node_type].join(" ").toLowerCase().includes(q));
});

function sortValue(row: MonthlyBillingRow, key: string): number | string | null {
  const value = (row as unknown as Record<string, unknown>)[key];
  return typeof value === "number" || typeof value === "string" ? value : null;
}

const sorter = useTableSort(() => rows.value, sortValue, { key: "points_spent", order: "descending" });
const pager = useClientPager(() => sorter.rows.value);
watch([keyword, sorter.key, sorter.order], () => pager.reset());

function fmtPoints(value: number): string {
  const v = Number(value || 0);
  return v.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
}

function fmtHours(value: number): string {
  return Number(value || 0).toFixed(1);
}

function roleText(role: string): string {
  if (role === "power_user") return "高级用户";
  if (role === "user") return "普通用户";
  return "无平台账号";
}

function overBudget(row: MonthlyBillingRow): boolean {
  const ratio = report.value?.budget_alert_ratio;
  return Boolean(ratio) && row.spent_ratio !== null && row.spent_ratio >= Number(ratio);
}

function isFutureMonth(date: Date): boolean {
  const current = getServerTodayDateText().slice(0, 7);
  const y = date.getFullYear();
  const m = String(date.getMonth() + 1).padStart(2, "0");
  return `${y}-${m}` > current;
}

let requestSeq = 0;
async function load(): Promise<void> {
  const seq = ++requestSeq;
  loading.value = true;
  error.value = "";
  try {
    const resp = await client().adminBillingMonthlyReport(month.value);
    if (seq !== requestSeq) return;
    report.value = resp;
    if (resp.month && resp.month !== month.value) month.value = resp.month;
  } catch (e: any) {
    if (seq === requestSeq) error.value = e?.message ?? String(e);
  } finally {
    if (seq === requestSeq) loading.value = false;
  }
}

async function exportCSV(): Promise<void> {
  exporting.value = true;
  try {
    const target = report.value?.month || month.value;
    const blob = await client().adminExportBillingMonthlyCSV(target);
    saveBlob(blob, `billing_${target}.csv`);
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    exporting.value = false;
  }
}

watch(month, () => {
  pager.reset();
  void load();
});

onMounted(() => {
  void load();
});

defineExpose({ load, loading });
</script>

<style scoped>
.billing-card {
  border: 1px solid var(--border-color);
  box-shadow: 0 8px 24px rgba(15, 23, 42, 0.06);
}
.billing-card :deep(.el-card__header) {
  padding: 12px 16px;
  background: #f7fbff;
  border-bottom: 1px solid var(--border-color);
}
.billing-head { display: flex; align-items: center; justify-content: space-between; gap: 10px 12px; flex-wrap: wrap; }
.billing-title { display: inline-flex; align-items: center; gap: 8px; font-weight: 700; }
.billing-icon {
  width: 28px;
  height: 28px;
  border-radius: 8px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
  background: linear-gradient(135deg, #0369a1, #0284c7);
  color: #e0f2fe;
  box-shadow: inset 0 0 0 1px rgba(255, 255, 255, 0.35);
}
.billing-icon :deep(svg) { width: 16px; height: 16px; }
.billing-actions { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.month-picker { width: 130px !important; }
.billing-search { width: min(240px, 100%); }
.billing-alert { margin-bottom: 12px; }
.billing-meta { display: flex; flex-wrap: wrap; gap: 4px 16px; margin-bottom: 10px; color: #64748b; font-size: 12px; font-variant-numeric: tabular-nums; }
.stack { display: flex; flex-direction: column; gap: 2px; min-width: 0; line-height: 1.35; }
.line { overflow: hidden; color: #94a3b8; font-size: 12px; text-overflow: ellipsis; white-space: nowrap; }
.line-strong { display: inline-block; max-width: 100%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; vertical-align: bottom; }
.muted { color: #94a3b8; }
.emphasis { color: #b45309; font-weight: 650; }
.negative { color: #dc2626; font-weight: 600; }
html.is-mobile-ui .billing-actions,
html.is-mobile-ui .billing-search { width: 100%; }
</style>
