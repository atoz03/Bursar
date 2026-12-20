<template>
  <div class="audit-page">
    <section class="ops-page-hero">
      <div class="ops-hero-copy">
        <div class="ops-title-row">
          <span class="ops-hero-icon"><el-icon><Cpu /></el-icon></span>
          <h1>进程审计</h1>
        </div>
      </div>
      <GlassTabs v-model="activeTab" class="ops-hero-tabs" :items="workspaceTabs" aria-label="进程审计工作区" />
      <div class="ops-hero-actions">
        <template v-if="activeTab === 'records'">
          <el-button plain @click="openDataTools">
            <el-icon><Tools /></el-icon>
            数据工具
          </el-button>
          <el-button type="primary" :loading="loading" @click="reload">
            <el-icon><Refresh /></el-icon>
            刷新
          </el-button>
        </template>
        <el-button v-else type="primary" :loading="Boolean(capacityPanel?.loading)" @click="capacityPanel?.load()">
          <el-icon><Refresh /></el-icon>
          刷新
        </el-button>
      </div>
    </section>

    <CapacityTrendPanel v-if="activeTab === 'capacity'" ref="capacityPanel" />
    <template v-else>
    <el-alert v-if="error" :title="error" type="error" show-icon @close="error = ''" />

    <div class="filter-bar">
      <el-date-picker
        v-model="rangeDays"
        type="daterange"
        value-format="YYYY-MM-DD"
        range-separator="至"
        start-placeholder="开始日期"
        end-placeholder="结束日期"
        clearable
        :editable="false"
        :disabled-date="disableFutureDate"
        @change="reload"
      />
      <el-autocomplete v-model="billingUsername" clearable placeholder="平台账号" :fetch-suggestions="queryBillingOptions" @select="reload" @keyup.enter="reload">
        <template #prefix><el-icon><User /></el-icon></template>
      </el-autocomplete>
      <el-autocomplete v-model="localUsername" clearable placeholder="节点账号" :fetch-suggestions="queryLocalOptions" @select="reload" @keyup.enter="reload">
        <template #prefix><el-icon><Monitor /></el-icon></template>
      </el-autocomplete>
      <el-checkbox v-model="unregisteredOnly" @change="reload">只看未登记</el-checkbox>
      <el-button type="primary" :loading="loading" @click="reload"><el-icon><Search /></el-icon>查询</el-button>
      <span class="quick-ranges">
        <el-button text size="small" @click="applyQuickRange(1)">今天</el-button>
        <el-button text size="small" @click="applyQuickRange(7)">近 7 天</el-button>
        <el-button text size="small" @click="applyQuickRange(30)">近 30 天</el-button>
        <el-button text size="small" @click="applyQuickRange(0)">全部</el-button>
      </span>
    </div>

    <div class="table-card">
      <div class="table-meta">
        <span>{{ appliedRangeText }}</span>
        <span>{{ auditCases.length }} 个账号</span>
      </div>

      <el-table
        :data="pagedCases"
        row-key="case_key"
        stripe
        v-loading="loading"
        empty-text="暂无进程记录"
        :row-class-name="rowClass"
        :expand-row-keys="expandedKeys"
        @expand-change="onExpandChange"
        @sort-change="onSortChange"
      >
        <el-table-column type="expand" fixed>
          <template #default="{ row }">
            <div class="detail" v-loading="detailOf(row).loading">
              <el-table :data="detailPageRows(row)" stripe size="small" empty-text="该区间没有采样">
                <el-table-column label="时间" min-width="170"><template #default="{ row: r }">{{ fmtTime(r.timestamp) }}</template></el-table-column>
                <el-table-column prop="node_id" label="节点" min-width="104" />
                <el-table-column prop="pid" label="PID" min-width="86" />
                <el-table-column label="CPU" min-width="88"><template #default="{ row: r }">{{ fmt1(r.cpu_percent) }}%</template></el-table-column>
                <el-table-column label="内存" min-width="104"><template #default="{ row: r }">{{ memoryText(r.memory_mb) }}</template></el-table-column>
                <el-table-column label="GPU" min-width="84"><template #default="{ row: r }">{{ Number(r.gpu_count || 0) }}</template></el-table-column>
                <el-table-column prop="command" label="命令" min-width="300" show-overflow-tooltip>
                  <template #default="{ row: r }"><code class="command">{{ r.command || '-' }}</code></template>
                </el-table-column>
              </el-table>
              <div v-if="detailOf(row).records.length > DETAIL_PAGE_SIZE" class="detail-pager">
                <el-pagination
                  :current-page="detailPage(row)"
                  :page-size="DETAIL_PAGE_SIZE"
                  :total="detailOf(row).records.length"
                  layout="total, prev, pager, next"
                  size="small"
                  background
                  @current-change="(value: number) => setDetailPage(row, value)"
                />
              </div>

              <template v-if="detailOf(row).kills.length">
                <div class="detail-title">处置记录</div>
                <el-table :data="detailOf(row).kills" stripe size="small">
                  <el-table-column label="时间" min-width="170"><template #default="{ row: k }">{{ fmtTime(k.timestamp) }}</template></el-table-column>
                  <el-table-column prop="node_id" label="节点" min-width="104" />
                  <el-table-column label="动作" min-width="150"><template #default="{ row: k }">{{ killActionLabel(k.action_type) }}</template></el-table-column>
                  <el-table-column label="PID" min-width="130"><template #default="{ row: k }">{{ killPidsText(k.pids) }}</template></el-table-column>
                  <el-table-column prop="reason" label="原因" min-width="220" show-overflow-tooltip />
                </el-table>
              </template>
            </div>
          </template>
        </el-table-column>

        <el-table-column label="账号" min-width="168" fixed>
          <template #default="{ row }">
            <div class="identity">
              <el-button v-if="row.registered" link type="primary" @click.stop="openPlatformProfile(row.billing_username)">{{ row.billing_username }}</el-button>
              <strong v-else>未登记</strong>
              <small>{{ row.local_username }}</small>
            </div>
          </template>
        </el-table-column>
        <el-table-column label="节点" min-width="132">
          <template #default="{ row }"><span class="nodes" :title="row.nodes">{{ row.nodes || '-' }}</span></template>
        </el-table-column>
        <el-table-column label="进程 / 采样" min-width="116" prop="record_count" sortable="custom">
          <template #default="{ row }">
            <div class="stacked">
              <span><b>{{ row.distinct_processes }}</b> / {{ row.record_count }}</span>
              <small>GPU {{ row.gpu_records }}</small>
            </div>
          </template>
        </el-table-column>
        <el-table-column label="峰值" min-width="124" prop="peak_cpu_percent" sortable="custom">
          <template #default="{ row }">
            <div class="stacked">
              <span>CPU {{ fmt1(row.peak_cpu_percent) }}%</span>
              <small>{{ memoryText(row.peak_memory_mb) }}</small>
            </div>
          </template>
        </el-table-column>
        <el-table-column label="积分" min-width="92" prop="total_cost" sortable="custom">
          <template #default="{ row }">{{ fmt2(row.total_cost) }}</template>
        </el-table-column>
        <el-table-column label="处置" min-width="80" prop="kill_count" sortable="custom" />
        <el-table-column label="最近出现" min-width="150" prop="last_seen_at" sortable="custom">
          <template #default="{ row }">{{ fmtTime(row.last_seen_at) }}</template>
        </el-table-column>
        <el-table-column label="操作" width="84" fixed="right">
          <template #default="{ row }">
            <el-button v-if="!row.registered" link type="danger" :loading="blacklistingKey === row.case_key" @click.stop="addUnregisteredToBlacklist(row)">拉黑</el-button>
            <span v-else class="muted">-</span>
          </template>
        </el-table-column>
      </el-table>

      <div class="pagination">
        <el-pagination v-model:current-page="page" v-model:page-size="pageSize" background layout="total, sizes, prev, pager, next" :page-sizes="[20, 50, 100]" :total="auditCases.length" />
      </div>
    </div>

    </template>

    <el-drawer v-model="dataToolsVisible" title="数据工具" size="min(680px, 94vw)" destroy-on-close append-to-body>
      <div class="data-tools" v-loading="retentionLoading">
        <div class="tool-block">
          <div class="block-head">
            <span>自动清理</span>
            <el-tag size="small" effect="plain" :type="retention?.enabled ? 'success' : 'info'">{{ retention?.enabled ? '已开启' : '已关闭' }}</el-tag>
          </div>
          <div class="retention-row">
            <span>滚动保留</span>
            <el-input-number v-model="retentionDays" :min="0" :max="3650" :step="1" :precision="0" size="small" @change="schedulePreview" />
            <span>天</span>
            <el-button size="small" type="primary" :loading="retentionSaving" :disabled="!retentionDirty" @click="saveRetention">保存</el-button>
          </div>
          <div class="block-facts">
            <span>当前 {{ integerText(retention?.current_records) }} 条</span>
            <span v-if="retention?.oldest_record_at">最早 {{ fmtTime(retention.oldest_record_at) }}</span>
            <span v-if="retentionDays > 0">窗口外 {{ integerText(retention?.preview_delete_records) }} 条</span>
          </div>
        </div>

        <el-form label-position="top">
          <el-form-item label="数据区间">
            <el-date-picker v-model="toolRangeDays" type="daterange" value-format="YYYY-MM-DD" range-separator="至" start-placeholder="开始日期" end-placeholder="结束日期" :disabled-date="usageRangeDisabledDate" @change="rangeEstimate = null" />
          </el-form-item>
        </el-form>
        <div class="tool-actions">
          <el-button :loading="exporting" :disabled="!canRunRangeAction" @click="exportCSV"><el-icon><Download /></el-icon>导出 CSV</el-button>
          <el-button :loading="estimatingRange" :disabled="!canRunRangeAction" @click="estimateRange">估算数据量</el-button>
          <el-button type="danger" plain :loading="deletingRange" :disabled="!canRunRangeAction" @click="deleteRangeRecords"><el-icon><Delete /></el-icon>删除原始采样</el-button>
        </div>
        <div v-if="rangeEstimate" class="estimate">
          <span>{{ rangeEstimate.records }} 条</span>
          <span>CSV {{ bytesText(rangeEstimate.estimated_csv_bytes) }}</span>
          <span>数据库 {{ bytesText(rangeEstimate.estimated_db_bytes) }}</span>
        </div>
      </div>
    </el-drawer>

    <PlatformUserDetailDialog v-model="profileVisible" :username="selectedProfileUsername" />
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { ElMessage, ElMessageBox } from "element-plus";
import { Cpu, Delete, Download, Monitor, Refresh, Search, Tools, User } from "@element-plus/icons-vue";
import { ApiClient, type ProcessAuditCase, type ProcessKillRecord, type UsageRecord, type UsageRetentionStatus } from "../../lib/api";
import { settingsState } from "../../lib/settingsStore";
import { authState } from "../../lib/authStore";
import GlassTabs, { type GlassTabItem } from "../../components/GlassTabs.vue";
import PlatformUserDetailDialog from "../../components/PlatformUserDetailDialog.vue";
import { formatServerDate, formatServerDateTime, getServerTodayDateText, shiftServerDateText } from "../../lib/time";
import CapacityTrendPanel from "./usage/CapacityTrendPanel.vue";

type AuditCaseRow = ProcessAuditCase & { case_key: string; kill_count: number };
type CaseDetail = { loading: boolean; records: UsageRecord[]; kills: ProcessKillRecord[] };

type WorkspaceTab = "records" | "capacity";

const PENDING_DETAIL: CaseDetail = { loading: true, records: [], kills: [] };

const route = useRoute();
const router = useRouter();
const workspaceTabs: GlassTabItem<WorkspaceTab>[] = [
  { key: "records", label: "进程记录" },
  { key: "capacity", label: "容量趋势" },
];
const activeTab = ref<WorkspaceTab>(tabFromQuery(route.query.tab));
const capacityPanel = ref<InstanceType<typeof CapacityTrendPanel> | null>(null);

const loading = ref(false);
const exporting = ref(false);
const estimatingRange = ref(false);
const deletingRange = ref(false);
const error = ref("");
const auditCases = ref<AuditCaseRow[]>([]);
const details = ref<Record<string, CaseDetail>>({});
const expandedKeys = ref<string[]>([]);
const availableDays = ref<Array<{ date: string; record_count: number; estimated_csv_bytes: number }>>([]);
const availableDaysLoaded = ref(false);
const rangeEstimate = ref<{ records: number; estimated_csv_bytes: number; estimated_db_bytes: number } | null>(null);
const retention = ref<UsageRetentionStatus | null>(null);
const retentionDays = ref(0);
const retentionLoading = ref(false);
const retentionSaving = ref(false);
let previewTimer: ReturnType<typeof setTimeout> | null = null;
const profileVisible = ref(false);
const selectedProfileUsername = ref("");
const dataToolsVisible = ref(false);

const billingUsername = ref("");
const localUsername = ref("");
const unregisteredOnly = ref(false);
const rangeDays = ref<string[]>([]);
const appliedRange = ref<string[]>([]);
const toolRangeDays = ref<string[]>([]);
const page = ref(1);
const pageSize = ref(20);
const sortProp = ref("");
const sortOrder = ref<"ascending" | "descending" | null>(null);
const blacklistingKey = ref("");
const billingOptions = ref<string[]>([]);
const localOptions = ref<string[]>([]);

const availableDaySet = computed(() => new Set(availableDays.value.map((item) => String(item.date || "").trim()).filter(Boolean)));
const canRunRangeAction = computed(() => toolRangeDays.value.length === 2 && !!toolRangeDays.value[0] && !!toolRangeDays.value[1]);
const appliedRangeText = computed(() => (appliedRange.value.length === 2 ? `${appliedRange.value[0]} 至 ${appliedRange.value[1]}` : "全部时间"));
const retentionDirty = computed(() => Math.round(Number(retentionDays.value || 0)) !== Number(retention.value?.retention_days || 0));

const sortedCases = computed(() => {
  if (!sortProp.value || !sortOrder.value) return auditCases.value;
  const direction = sortOrder.value === "ascending" ? 1 : -1;
  const key = sortProp.value as keyof AuditCaseRow;
  return [...auditCases.value].sort((a, b) => {
    const left = a[key];
    const right = b[key];
    if (typeof left === "number" && typeof right === "number") return (left - right) * direction;
    return String(left ?? "").localeCompare(String(right ?? "")) * direction;
  });
});
const pagedCases = computed(() => sortedCases.value.slice((page.value - 1) * pageSize.value, page.value * pageSize.value));

function tabFromQuery(value: unknown): WorkspaceTab {
  return String(value || "") === "capacity" ? "capacity" : "records";
}

function client() { return new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken }); }
function fmt1(value: unknown): string { return Number(value || 0).toFixed(1); }
function fmt2(value: unknown): string { return Number(value || 0).toFixed(2); }
function fmtTime(value: unknown): string { return formatServerDateTime(String(value || "")); }
function memoryText(value: unknown): string { const mb = Number(value || 0); return mb >= 1024 ? `${(mb / 1024).toFixed(1)} GB` : `${mb.toFixed(0)} MB`; }
function bytesText(value: unknown): string { const x = Number(value || 0); if (x < 1024) return `${x} B`; if (x < 1024 ** 2) return `${(x / 1024).toFixed(2)} KB`; if (x < 1024 ** 3) return `${(x / 1024 ** 2).toFixed(2)} MB`; return `${(x / 1024 ** 3).toFixed(2)} GB`; }
function integerText(value: unknown): string { return Math.max(0, Number(value || 0)).toLocaleString("zh-CN"); }
function disableFutureDate(date: Date): boolean { return formatServerDate(date) > getServerTodayDateText(); }
function usageRangeDisabledDate(date: Date): boolean { return disableFutureDate(date) || (availableDaysLoaded.value && !availableDaySet.value.has(formatServerDate(date))); }
function killActionLabel(type: string): string { if (type === "kill_all_processes") return "终止用户全部进程"; if (type === "kill_all_user_processes") return "终止全部用户进程"; if (type === "kill_process") return "终止指定进程"; return type || "-"; }
function killPidsText(pids: number[] | undefined): string { return Array.isArray(pids) && pids.length ? pids.join(", ") : "-"; }
function rowClass({ row }: { row: AuditCaseRow }): string { return row.registered ? "" : "row-unregistered"; }
function caseKey(row: Pick<ProcessAuditCase, "username" | "local_username">): string { return `${row.username || "-"}::${row.local_username || "-"}`; }

// A kill record and a rollup row describe the same subject when the platform
// identity and the node account match; unregistered subjects have no platform
// identity to compare, so the node account carries the match on its own.
function subjectKey(registered: boolean, billing: string, local: string): string {
  return `${registered ? billing || "" : ""}::${local || "-"}`;
}

function onSortChange({ prop, order }: { prop: string | null; order: "ascending" | "descending" | null }) {
  sortProp.value = prop || "";
  sortOrder.value = order;
  page.value = 1;
}

function detailOf(row: AuditCaseRow): CaseDetail { return details.value[row.case_key] ?? PENDING_DETAIL; }
// Expanded rows page their samples (up to 1000 per account) instead of scrolling inside the row.
const DETAIL_PAGE_SIZE = 20;
const detailPages = ref<Record<string, number>>({});
function detailPage(row: AuditCaseRow): number { return detailPages.value[row.case_key] ?? 1; }
function setDetailPage(row: AuditCaseRow, value: number) { detailPages.value = { ...detailPages.value, [row.case_key]: value }; }
function detailPageRows(row: AuditCaseRow): UsageRecord[] {
  const start = (detailPage(row) - 1) * DETAIL_PAGE_SIZE;
  return detailOf(row).records.slice(start, start + DETAIL_PAGE_SIZE);
}

function queryOptions(values: string[], query: string, cb: (items: Array<{ value: string }>) => void) {
  const q = String(query || "").trim().toLowerCase();
  cb(values.filter((value) => !q || value.toLowerCase().includes(q)).slice(0, 50).map((value) => ({ value })));
}
function queryBillingOptions(query: string, cb: (items: Array<{ value: string }>) => void) { queryOptions(billingOptions.value, query, cb); }
function queryLocalOptions(query: string, cb: (items: Array<{ value: string }>) => void) { queryOptions(localOptions.value, query, cb); }

function refreshAccountOptions() {
  const billing = new Set<string>(billingOptions.value);
  const local = new Set<string>(localOptions.value);
  for (const row of auditCases.value) {
    const billingName = row.registered ? String(row.billing_username || "").trim() : "";
    const localName = String(row.local_username || "").trim();
    if (billingName) billing.add(billingName);
    if (localName && localName !== "-") local.add(localName);
  }
  billingOptions.value = Array.from(billing).sort((a, b) => a.localeCompare(b));
  localOptions.value = Array.from(local).sort((a, b) => a.localeCompare(b));
}

async function loadAccountOptions() {
  const [usersResult, accountsResult] = await Promise.allSettled([client().adminUsers(), client().adminAccounts()]);
  const billing = new Set<string>(billingOptions.value);
  const local = new Set<string>(localOptions.value);
  if (usersResult.status === "fulfilled") {
    for (const user of usersResult.value.users ?? []) {
      const username = String(user.username || user.Username || "").trim();
      if (username) billing.add(username);
    }
  }
  if (accountsResult.status === "fulfilled") {
    for (const account of accountsResult.value.accounts ?? []) {
      const billingName = String(account.billing_username || "").trim();
      const localName = String(account.local_username || "").trim();
      if (billingName) billing.add(billingName);
      if (localName) local.add(localName);
    }
  }
  billingOptions.value = Array.from(billing).sort((a, b) => a.localeCompare(b));
  localOptions.value = Array.from(local).sort((a, b) => a.localeCompare(b));
}

function applyQuickRange(days: number) {
  if (days <= 0) rangeDays.value = [];
  else {
    const end = getServerTodayDateText();
    rangeDays.value = [shiftServerDateText(end, -(days - 1)), end];
  }
  reload();
}

async function reload() {
  loading.value = true;
  error.value = "";
  try {
    const response = await client().adminUsage({
      billingUsername: billingUsername.value,
      localUsername: localUsername.value,
      unregisteredOnly: unregisteredOnly.value,
      from: rangeDays.value[0] || undefined,
      to: rangeDays.value[1] || undefined,
      limit: 1,
      includeRecords: false,
    });
    const killCounts = new Map<string, number>();
    for (const item of response.kill_records ?? []) {
      const key = subjectKey(item.registered !== false, item.billing_username || "", item.local_username || "-");
      killCounts.set(key, (killCounts.get(key) || 0) + 1);
    }
    auditCases.value = (response.audit_cases ?? []).map((item) => ({
      ...item,
      case_key: caseKey(item),
      kill_count: killCounts.get(subjectKey(item.registered, item.billing_username, item.local_username)) || 0,
    }));
    details.value = {};
    detailPages.value = {};
    expandedKeys.value = [];
    refreshAccountOptions();
    appliedRange.value = [...rangeDays.value];
    page.value = 1;
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    loading.value = false;
  }
}

async function onExpandChange(row: AuditCaseRow, expanded: AuditCaseRow[] | boolean) {
  const open = Array.isArray(expanded) ? expanded.some((item) => item.case_key === row.case_key) : !!expanded;
  // The table keeps rows open by key across a reload, but only reports a change
  // when one is clicked, so the open set is tracked here and cleared on reload.
  expandedKeys.value = Array.isArray(expanded)
    ? expanded.map((item) => item.case_key)
    : open
      ? Array.from(new Set([...expandedKeys.value, row.case_key]))
      : expandedKeys.value.filter((key) => key !== row.case_key);
  if (!open || details.value[row.case_key]) return;
  details.value = { ...details.value, [row.case_key]: { loading: true, records: [], kills: [] } };
  try {
    const response = await client().adminUsage({
      billingUsername: row.username,
      // The rollup renders a missing node account as "-"; sending that back as a
      // filter would match nothing, so fall back to the account filter alone.
      localUsername: row.local_username === "-" ? "" : row.local_username,
      from: appliedRange.value[0],
      to: appliedRange.value[1],
      limit: 1000,
    });
    details.value = { ...details.value, [row.case_key]: { loading: false, records: response.records ?? [], kills: response.kill_records ?? [] } };
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    details.value = { ...details.value, [row.case_key]: { loading: false, records: [], kills: [] } };
  }
}

function openPlatformProfile(username: string) {
  selectedProfileUsername.value = String(username || "").trim();
  if (selectedProfileUsername.value) profileVisible.value = true;
}

async function loadRetention(previewDays?: number) {
  const response = await client().adminUsageRetentionGet(previewDays);
  retention.value = response;
  if (previewDays === undefined) retentionDays.value = Number(response.retention_days || 0);
}

function schedulePreview() {
  if (previewTimer) clearTimeout(previewTimer);
  previewTimer = setTimeout(() => {
    loadRetention(Math.round(Number(retentionDays.value || 0))).catch((e: any) => { error.value = e?.message ?? String(e); });
  }, 350);
}

async function saveRetention() {
  const days = Math.min(3650, Math.max(0, Math.round(Number(retentionDays.value || 0))));
  if (Number(retention.value?.preview_retention_days) !== days) {
    try { await loadRetention(days); } catch (e: any) { error.value = e?.message ?? String(e); return; }
  }
  const outside = Number(retention.value?.preview_delete_records || 0);
  if (outside > 0) {
    try {
      await ElMessageBox.confirm(`保留 ${days} 天后，窗口外的 ${integerText(outside)} 条采样会被后台任务清理。`, "自动清理", { type: "warning", confirmButtonText: "保存", cancelButtonText: "取消" });
    } catch { return; }
  }
  retentionSaving.value = true;
  try {
    retention.value = await client().adminUsageRetentionSet({ retention_days: days });
    retentionDays.value = days;
    ElMessage.success(days ? `滚动保留 ${days} 天` : "已关闭自动清理");
  } catch (e: any) { error.value = e?.message ?? String(e); } finally { retentionSaving.value = false; }
}

async function openDataTools() {
  dataToolsVisible.value = true;
  retentionLoading.value = true;
  try {
    await Promise.all([
      loadRetention(),
      availableDaysLoaded.value
        ? Promise.resolve()
        : client().adminUsageDays({ billingUsername: billingUsername.value, localUsername: localUsername.value }).then((response) => {
            availableDays.value = response.days ?? [];
            availableDaysLoaded.value = true;
          }),
    ]);
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    retentionLoading.value = false;
  }
}

async function exportCSV() {
  if (!canRunRangeAction.value) return;
  exporting.value = true;
  try {
    const blob = await client().adminExportUsageCSV({ billingUsername: billingUsername.value, localUsername: localUsername.value, from: toolRangeDays.value[0], to: toolRangeDays.value[1], limit: 20000 });
    const url = URL.createObjectURL(blob);
    const anchor = document.createElement("a");
    anchor.href = url;
    anchor.download = `process_audit_${toolRangeDays.value[0]}_${toolRangeDays.value[1]}.csv`;
    document.body.appendChild(anchor);
    anchor.click();
    anchor.remove();
    URL.revokeObjectURL(url);
    ElMessage.success("已开始下载");
  } catch (e: any) { error.value = e?.message ?? String(e); } finally { exporting.value = false; }
}

async function estimateRange() {
  if (!canRunRangeAction.value) return;
  estimatingRange.value = true;
  try {
    const response = await client().adminUsageRangeEstimate({ from: toolRangeDays.value[0], to: toolRangeDays.value[1], billingUsername: billingUsername.value, localUsername: localUsername.value });
    rangeEstimate.value = { records: Number(response.records || 0), estimated_csv_bytes: Number(response.estimated_csv_bytes || 0), estimated_db_bytes: Number(response.estimated_db_bytes || 0) };
  } catch (e: any) { error.value = e?.message ?? String(e); } finally { estimatingRange.value = false; }
}

async function deleteRangeRecords() {
  if (!canRunRangeAction.value) return;
  if (!rangeEstimate.value) await estimateRange();
  if (!rangeEstimate.value) return;
  try {
    await ElMessageBox.confirm(`删除 ${toolRangeDays.value[0]} 至 ${toolRangeDays.value[1]} 的 ${rangeEstimate.value.records} 条原始采样？处置记录会保留。`, "删除原始采样", { type: "warning", confirmButtonText: "删除", cancelButtonText: "取消" });
  } catch { return; }
  deletingRange.value = true;
  try {
    const response = await client().adminUsageDeleteRange({ from: toolRangeDays.value[0], to: toolRangeDays.value[1], billing_username: billingUsername.value, local_username: localUsername.value, confirm: true });
    ElMessage.success(`已删除 ${Number(response.deleted_records || 0)} 条`);
    rangeEstimate.value = null;
    availableDaysLoaded.value = false;
    await reload();
  } catch (e: any) { error.value = e?.message ?? String(e); } finally { deletingRange.value = false; }
}

async function addUnregisteredToBlacklist(row: AuditCaseRow) {
  const nodeIDs = String(row.nodes || "").split(",").map((item) => item.trim()).filter(Boolean);
  if (!row.local_username || row.local_username === "-" || !nodeIDs.length) { ElMessage.warning("缺少节点账号或节点"); return; }
  try {
    await ElMessageBox.confirm(`将 ${row.local_username} 加入 ${nodeIDs.length} 个节点的黑名单并断开 SSH？`, "处置未登记账号", { type: "warning", confirmButtonText: "处置", cancelButtonText: "取消" });
  } catch { return; }
  blacklistingKey.value = row.case_key;
  try {
    const results = await Promise.allSettled(nodeIDs.map((nodeID) => client().adminUpsertBlacklist(nodeID, [row.local_username], [])));
    const success = results.filter((item) => item.status === "fulfilled").length;
    if (success === results.length) ElMessage.success(`已在 ${success} 个节点完成处置`);
    else ElMessage.warning(`成功 ${success}，失败 ${results.length - success}`);
    await reload();
  } catch (e: any) { error.value = e?.message ?? String(e); } finally { blacklistingKey.value = ""; }
}

// The process list is loaded when its tab is first shown, not when only the capacity tab is open.
let recordsRequested = false;
function ensureRecords() {
  if (recordsRequested || activeTab.value !== "records") return;
  recordsRequested = true;
  void reload();
  void loadAccountOptions();
}
ensureRecords();

watch(activeTab, (tab) => {
  ensureRecords();
  if (tabFromQuery(route.query.tab) === tab) return;
  const query = { ...route.query };
  if (tab === "records") delete query.tab;
  else query.tab = tab;
  void router.replace({ query });
});
watch(
  () => route.query.tab,
  (value) => {
    activeTab.value = tabFromQuery(value);
  },
);
</script>

<style scoped>
.audit-page { display: flex; flex-direction: column; gap: 12px; min-width: 0; }

.filter-bar,
.table-card { border: 1px solid var(--border-light); border-radius: var(--radius-lg); background: var(--bg-card); }
.filter-bar { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; padding: 12px 14px; }
.filter-bar :deep(.el-date-editor) { width: 248px; }
.filter-bar :deep(.el-autocomplete) { width: 168px; }
.quick-ranges { display: flex; align-items: center; gap: 2px; }

.table-card { padding: 4px 14px 12px; }
.table-meta { display: flex; gap: 14px; padding: 10px 2px; color: var(--text-tertiary); font-size: 12px; }
.pagination { display: flex; justify-content: flex-end; padding-top: 10px; }

.identity, .stacked { display: flex; flex-direction: column; align-items: flex-start; line-height: 1.35; }
.identity strong { color: var(--error-color); }
.identity small, .stacked small { margin-top: 2px; color: var(--text-muted); font-size: 11px; }
.nodes { display: block; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.muted { color: var(--text-muted); }
.command { color: var(--text-secondary); font-family: "SFMono-Regular", Consolas, "Liberation Mono", monospace; font-size: 12px; }
:deep(.row-unregistered > td:first-child) { box-shadow: inset 3px 0 var(--error-color); }

.detail { padding: 10px 12px 12px; }
.detail-title { margin: 12px 0 6px; color: var(--text-secondary); font-size: 13px; font-weight: 650; }
.detail-pager { display: flex; justify-content: flex-end; margin-top: 8px; }

.data-tools { display: flex; flex-direction: column; gap: 12px; }
.tool-block { padding: 12px 14px; border: 1px solid var(--border-light); border-radius: var(--radius-md); }
.block-head { display: flex; align-items: center; gap: 8px; color: var(--text-secondary); font-weight: 650; }
.retention-row { display: flex; align-items: center; gap: 8px; margin-top: 10px; color: var(--text-secondary); font-size: 13px; }
.retention-row :deep(.el-input-number) { width: 120px; }
.block-facts { display: flex; gap: 16px; flex-wrap: wrap; margin-top: 8px; color: var(--text-tertiary); font-size: 12px; }
.tool-actions { display: flex; gap: 8px; flex-wrap: wrap; }
.estimate { display: flex; gap: 16px; padding: 10px 12px; border-radius: var(--radius-md); color: var(--text-secondary); background: var(--bg-tertiary); font-size: 13px; }

@media (max-width: 900px) {
  .filter-bar :deep(.el-date-editor),
  .filter-bar :deep(.el-autocomplete) { width: 100%; }
  .quick-ranges { margin-left: 0; }
}
</style>
