<template>
  <el-card class="status-card">
    <template #header>
      <div class="card-head">
        <strong>
          操作审计<span class="card-count">{{ countText }}</span>
          <InfoTip :items="rules" :width="360" />
        </strong>
        <el-button :loading="exporting" @click="exportCSV">
          <el-icon><Download /></el-icon>
          导出 CSV
        </el-button>
      </div>
    </template>

    <div class="audit-filters">
      <el-select v-model="filters.actor" class="audit-filter" clearable filterable placeholder="操作人">
        <el-option v-for="actor in actors" :key="actor" :label="actor" :value="actor" />
      </el-select>
      <el-select v-model="filters.group" class="audit-filter" clearable filterable placeholder="模块">
        <el-option v-for="group in groups" :key="group" :label="auditGroupLabel(group)" :value="group" />
      </el-select>
      <el-select v-model="filters.action" class="audit-filter wide" clearable filterable placeholder="动作">
        <el-option v-for="action in actionOptions" :key="action" :label="auditActionLabel(action)" :value="action" />
      </el-select>
      <el-select v-model="filters.targetType" class="audit-filter" clearable filterable placeholder="对象类型">
        <el-option v-for="target in targetTypes" :key="target" :label="auditTargetLabel(target)" :value="target" />
      </el-select>
      <el-select v-model="filters.status" class="audit-filter narrow" clearable placeholder="结果">
        <el-option v-for="status in STATUSES" :key="status" :label="auditStatusLabel(status)" :value="status" />
      </el-select>
      <div class="audit-range">
        <el-date-picker
          v-model="filters.range"
          type="daterange"
          value-format="YYYY-MM-DD"
          unlink-panels
          start-placeholder="开始日期"
          end-placeholder="结束日期"
        />
      </div>
      <el-input v-model="filters.q" class="audit-search" clearable placeholder="搜索对象、摘要、操作人或 IP" @keyup.enter="load">
        <template #prefix><el-icon><Search /></el-icon></template>
      </el-input>
    </div>

    <el-alert v-if="error" class="card-alert" type="error" show-icon :closable="false" :title="error" />

    <el-table
      v-loading="loading && !logs.length"
      :data="pager.rows"
      size="small"
      row-key="id"
      class="audit-table"
      empty-text="没有符合条件的操作记录"
      @sort-change="sorter.onSortChange"
      @row-click="openDetail"
    >
      <el-table-column label="时间" prop="created_at" min-width="146" sortable="custom">
        <template #default="{ row }"><span class="mono">{{ formatServerDateTime(row.created_at) }}</span></template>
      </el-table-column>
      <el-table-column label="操作人" prop="actor" min-width="112" sortable="custom">
        <template #default="{ row }">
          <div class="stack">
            <strong>{{ row.actor }}</strong>
            <span class="node-line">{{ auditRoleLabel(row.actor_role) }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="动作" prop="action" min-width="138" sortable="custom">
        <template #default="{ row }"><span :title="row.action">{{ auditActionLabel(row.action) }}</span></template>
      </el-table-column>
      <el-table-column label="对象" prop="target_id" min-width="150" sortable="custom">
        <template #default="{ row }">
          <div class="stack">
            <span>{{ auditTargetLabel(row.target_type) }}</span>
            <span class="node-line mono" :title="row.target_id">{{ row.target_id || "-" }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="结果" prop="status" min-width="68" sortable="custom">
        <template #default="{ row }">
          <el-tag size="small" :type="statusTag(row.status)" effect="light">{{ auditStatusLabel(row.status) }}</el-tag>
        </template>
      </el-table-column>
      <el-table-column label="摘要" prop="summary" min-width="220">
        <template #default="{ row }">
          <div class="stack">
            <span class="summary-line" :title="row.summary">{{ row.summary || "-" }}</span>
            <span v-if="row.error_message" class="node-line emphasis" :title="row.error_message">{{ row.error_message }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="来源 IP" prop="client_ip" min-width="104" sortable="custom">
        <template #default="{ row }"><span class="mono">{{ row.client_ip || "-" }}</span></template>
      </el-table-column>
    </el-table>
    <TablePager :pager="pager" />

    <el-drawer v-model="detailVisible" size="min(720px, 94vw)" append-to-body destroy-on-close>
      <template #header>
        <span class="drawer-title">
          <span>{{ detail ? auditActionLabel(detail.action) : "操作详情" }}</span>
          <span v-if="detail" class="sub mono">#{{ detail.id }}</span>
        </span>
      </template>
      <template v-if="detail">
        <el-descriptions :column="2" border size="small" class="audit-desc">
          <el-descriptions-item label="时间">{{ formatServerDateTime(detail.created_at) }}</el-descriptions-item>
          <el-descriptions-item label="结果">
            <el-tag size="small" :type="statusTag(detail.status)" effect="light">{{ auditStatusLabel(detail.status) }}</el-tag>
          </el-descriptions-item>
          <el-descriptions-item label="操作人">{{ detail.actor }}</el-descriptions-item>
          <el-descriptions-item label="角色">{{ auditRoleLabel(detail.actor_role) }}</el-descriptions-item>
          <el-descriptions-item label="动作">
            {{ auditActionLabel(detail.action) }}<span class="sub mono">{{ detail.action }}</span>
          </el-descriptions-item>
          <el-descriptions-item label="对象">
            {{ auditTargetLabel(detail.target_type) }}<span class="sub mono">{{ detail.target_id || "-" }}</span>
          </el-descriptions-item>
          <el-descriptions-item label="来源 IP"><span class="mono">{{ detail.client_ip || "-" }}</span></el-descriptions-item>
          <el-descriptions-item label="记录 ID"><span class="mono">{{ detail.id }}</span></el-descriptions-item>
          <el-descriptions-item label="摘要" :span="2">{{ detail.summary || "-" }}</el-descriptions-item>
          <el-descriptions-item v-if="detail.error_message" label="错误信息" :span="2">
            <span class="emphasis">{{ detail.error_message }}</span>
          </el-descriptions-item>
        </el-descriptions>
        <div class="json-block">
          <div class="json-title">变更前</div>
          <pre v-if="hasJSON(detail.before_json)" class="json-body">{{ prettyJSON(detail.before_json) }}</pre>
          <div v-else class="muted">-</div>
        </div>
        <div class="json-block">
          <div class="json-title">请求与结果</div>
          <pre v-if="hasJSON(detail.after_json)" class="json-body">{{ prettyJSON(detail.after_json) }}</pre>
          <div v-else class="muted">-</div>
        </div>
      </template>
    </el-drawer>
  </el-card>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { ElMessage } from "element-plus";
import { Download, Search } from "@element-plus/icons-vue";
import { ApiClient, type AdminAuditLog, type AdminAuditLogsQuery } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { settingsState } from "../../../lib/settingsStore";
import { useClientPager } from "../../../lib/pager";
import { useTableSort } from "../../../lib/tableSort";
import { formatServerDateTime, toServerEpochMs } from "../../../lib/time";
import { saveBlob } from "../../../lib/download";
import InfoTip from "../../../components/InfoTip.vue";
import TablePager from "../../../components/TablePager.vue";
import {
  AUDIT_TARGET_LABELS,
  auditActionLabel,
  auditGroupLabel,
  auditGroupOf,
  auditRoleLabel,
  auditStatusLabel,
  auditTargetLabel,
} from "./auditLabels";

const FETCH_LIMIT = 500;
const STATUSES = ["ok", "error", "denied"];

const logs = ref<AdminAuditLog[]>([]);
const total = ref(0);
const actors = ref<string[]>([]);
const catalog = ref<Array<{ action: string; target_type: string }>>([]);
const loading = ref(false);
const exporting = ref(false);
const error = ref("");
const lastRefreshAt = ref(0);
const detailVisible = ref(false);
const detail = ref<AdminAuditLog | null>(null);

const filters = reactive({
  actor: "",
  group: "",
  action: "",
  targetType: "",
  status: "",
  q: "",
  range: [] as string[],
});

const rules = [
  "记录管理员与高级用户在后台发起的变更操作与数据导出，权限不足被拒绝和执行失败的请求也会记录。",
  "密码、令牌、私钥、提取码等字段在写入前替换为 [redacted]；Webhook 地址只保留主机名。",
  "列表显示筛选结果中最新的 500 条；导出 CSV 最多 20000 条。",
];

const client = () => new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });

const groups = computed(() => {
  const seen = new Set<string>();
  for (const item of catalog.value) seen.add(auditGroupOf(item.action));
  return [...seen].sort((a, b) => auditGroupLabel(a).localeCompare(auditGroupLabel(b), "zh-Hans-CN"));
});

const actionOptions = computed(() =>
  catalog.value.map((item) => item.action).filter((action) => !filters.group || auditGroupOf(action) === filters.group),
);

const targetTypes = computed(() => {
  const seen = new Set<string>(Object.keys(AUDIT_TARGET_LABELS));
  for (const item of catalog.value) seen.add(item.target_type);
  return [...seen].sort((a, b) => auditTargetLabel(a).localeCompare(auditTargetLabel(b), "zh-Hans-CN"));
});

const countText = computed(() => (total.value > logs.value.length ? `${logs.value.length}/${total.value}` : String(total.value)));

function query(): AdminAuditLogsQuery {
  return {
    actor: filters.actor,
    action: filters.action || filters.group,
    targetType: filters.targetType,
    status: filters.status,
    q: filters.q.trim(),
    from: filters.range?.[0] || "",
    to: filters.range?.[1] || "",
  };
}

function sortValue(row: AdminAuditLog, key: string): number | string | null {
  if (key === "created_at") return toServerEpochMs(row.created_at);
  if (key === "action") return auditActionLabel(row.action);
  const value = (row as unknown as Record<string, unknown>)[key];
  return typeof value === "string" || typeof value === "number" ? value : null;
}

const sorter = useTableSort(() => logs.value, sortValue);
const pager = useClientPager(() => sorter.rows.value);
watch([sorter.key, sorter.order], () => pager.reset());

function statusTag(status: string): "success" | "danger" | "warning" | "info" {
  if (status === "ok") return "success";
  if (status === "error") return "danger";
  if (status === "denied") return "warning";
  return "info";
}

function hasJSON(value: unknown): boolean {
  if (value === null || value === undefined) return false;
  if (typeof value === "object") return Object.keys(value as object).length > 0;
  return true;
}

function prettyJSON(value: unknown): string {
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return String(value);
  }
}

function openDetail(row: AdminAuditLog): void {
  detail.value = row;
  detailVisible.value = true;
}

let requestSeq = 0;
async function load(): Promise<void> {
  const seq = ++requestSeq;
  loading.value = true;
  error.value = "";
  try {
    const resp = await client().adminAuditLogs({ ...query(), limit: FETCH_LIMIT });
    if (seq !== requestSeq) return;
    logs.value = resp.logs || [];
    total.value = Number(resp.total || 0);
    actors.value = resp.actors || [];
    catalog.value = resp.actions || [];
    lastRefreshAt.value = Date.now();
  } catch (e: any) {
    if (seq === requestSeq) error.value = e?.message ?? String(e);
  } finally {
    if (seq === requestSeq) loading.value = false;
  }
}

async function exportCSV(): Promise<void> {
  exporting.value = true;
  try {
    const blob = await client().adminExportAuditLogsCSV(query());
    const stamp = new Date().toISOString().slice(0, 19).replace(/[-:T]/g, "");
    saveBlob(blob, `admin_audit_${stamp}.csv`);
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    exporting.value = false;
  }
}

let debounceTimer: ReturnType<typeof setTimeout> | null = null;
function scheduleLoad(): void {
  if (debounceTimer) clearTimeout(debounceTimer);
  debounceTimer = setTimeout(() => {
    pager.reset();
    void load();
  }, 350);
}

watch(
  () => filters.group,
  () => {
    if (filters.action && auditGroupOf(filters.action) !== filters.group) filters.action = "";
  },
);
watch(
  () => [filters.actor, filters.group, filters.action, filters.targetType, filters.status, filters.q, filters.range?.join("|")],
  scheduleLoad,
);

onMounted(() => {
  void load();
});

onBeforeUnmount(() => {
  if (debounceTimer) clearTimeout(debounceTimer);
});

defineExpose({ load, loading, lastRefreshAt });
</script>

<style scoped src="./statusPanel.css"></style>
<style scoped>
.audit-filters { display: flex; flex-wrap: wrap; gap: 8px 10px; margin-bottom: 12px; }
.audit-filter { width: 150px; }
.audit-filter.wide { width: 190px; }
.audit-filter.narrow { width: 108px; }
.audit-range { flex: 0 0 260px; width: 260px; }
.audit-range :deep(.el-date-editor) { width: 100%; }
.audit-search { width: min(260px, 100%); }
.audit-table :deep(.el-table__row) { cursor: pointer; }
.summary-line { overflow: hidden; color: #334155; text-overflow: ellipsis; white-space: nowrap; }
.drawer-title { color: #0f172a; font-size: 16px; font-weight: 650; }
.audit-desc { margin-bottom: 16px; }
.audit-desc :deep(.el-descriptions__label) { width: 76px; white-space: nowrap; }
.json-block + .json-block { margin-top: 14px; }
.json-title { margin-bottom: 6px; color: #475569; font-size: 13px; font-weight: 650; }
.json-body {
  margin: 0;
  padding: 12px 14px;
  border: 1px solid rgba(148, 163, 184, .28);
  border-radius: 12px;
  background: rgba(241, 245, 249, .7);
  color: #0f172a;
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 12px;
  line-height: 1.55;
  white-space: pre-wrap;
  word-break: break-all;
}
html.is-mobile-ui .audit-filter,
html.is-mobile-ui .audit-filter.wide,
html.is-mobile-ui .audit-filter.narrow,
html.is-mobile-ui .audit-range { flex-basis: 100%; }
html.is-mobile-ui .audit-range,
html.is-mobile-ui .audit-search { width: 100% !important; }
</style>
