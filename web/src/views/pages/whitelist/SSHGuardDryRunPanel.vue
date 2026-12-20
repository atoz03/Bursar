<template>
  <div class="dry-run">
    <div class="dry-run-toolbar">
      <div class="dry-run-title">
        <GlassTabs v-model="view" size="small" :items="viewTabs" aria-label="灰度预览视图" />
        <InfoTip :items="rules" :width="400" />
      </div>
      <div class="dry-run-actions">
        <span v-if="generatedAt" class="ops-sync-meta">{{ `生成于 ${formatServerHMS(generatedAt)}` }}</span>
        <el-select v-model="days" class="days-select" size="default">
          <el-option v-for="d in DAY_OPTIONS" :key="d" :label="`最近 ${d} 天`" :value="d" />
        </el-select>
        <el-input v-model="keyword" class="dry-run-search" clearable placeholder="搜索节点或账号">
          <template #prefix><el-icon><Search /></el-icon></template>
        </el-input>
      </div>
    </div>

    <el-alert v-if="error" class="card-alert" type="error" show-icon :closable="false" :title="error" />

    <template v-if="view === 'nodes'">
      <el-table
        v-loading="loading && !nodes.length"
        :data="nodePager.rows"
        size="small"
        row-key="node_id"
        empty-text="暂无节点"
        @sort-change="nodeSorter.onSortChange"
      >
        <el-table-column label="节点" prop="node_id" min-width="96" sortable="custom">
          <template #default="{ row }">
            <div class="stack">
              <span><span class="online-dot" :class="{ on: row.online }" :title="row.online ? '在线' : '离线'" /><strong>{{ row.node_id }}</strong></span>
              <span class="node-line" :title="row.last_report_at ? formatServerDateTime(row.last_report_at) : ''">{{ ageText(secondsSince(row.last_report_at)) }}</span>
            </div>
          </template>
        </el-table-column>
        <el-table-column label="拦截" prop="ssh_guard_enabled" min-width="62" sortable="custom">
          <template #default="{ row }"><span :class="{ muted: !row.ssh_guard_enabled }">{{ row.ssh_guard_enabled ? "开启" : "关闭" }}</span></template>
        </el-table-column>
        <el-table-column label="独占" prop="exclusive_enabled" min-width="58" sortable="custom">
          <template #default="{ row }"><span :class="{ muted: !row.exclusive_enabled }">{{ row.exclusive_enabled ? "是" : "否" }}</span></template>
        </el-table-column>
        <el-table-column label="允许名单" prop="allowlist_count" min-width="88" sortable="custom">
          <template #default="{ row }">{{ row.allow_all_local_users ? `${row.allowlist_count} · *` : row.allowlist_count }}</template>
        </el-table-column>
        <el-table-column label="黑名单" prop="denylist_count" min-width="74" sortable="custom">
          <template #default="{ row }"><span :class="countClass(row.denylist_count)">{{ row.denylist_count }}</span></template>
        </el-table-column>
        <el-table-column label="豁免" prop="exempt_count" min-width="62" sortable="custom" />
        <el-table-column label="最近 401" prop="recent_auth_failures" min-width="88" sortable="custom">
          <template #default="{ row }">
            <span :class="countClass(row.recent_auth_failures)" :title="row.last_auth_failure_at ? formatServerDateTime(row.last_auth_failure_at) : ''">{{ row.recent_auth_failures }}</span>
          </template>
        </el-table-column>
        <el-table-column label="策略拉取" prop="guard_state_fetched_at" min-width="96" sortable="custom">
          <template #default="{ row }">
            <span v-if="row.guard_state_fetched_at" :title="formatServerDateTime(row.guard_state_fetched_at)">{{ ageText(secondsSince(row.guard_state_fetched_at)) }}</span>
            <span v-else class="muted">-</span>
          </template>
        </el-table-column>
        <el-table-column label="活跃账号" prop="active_users" min-width="86" sortable="custom" />
        <el-table-column label="立即影响" prop="would_impact_now" min-width="86" sortable="custom">
          <template #default="{ row }"><span :class="countClass(row.would_impact_now)">{{ row.would_impact_now }}</span></template>
        </el-table-column>
        <el-table-column label="下次登录拒绝" prop="would_refuse_next_login" min-width="112" sortable="custom">
          <template #default="{ row }"><span :class="countClass(row.would_refuse_next_login)">{{ row.would_refuse_next_login }}</span></template>
        </el-table-column>
      </el-table>
      <TablePager :pager="nodePager" />
    </template>

    <template v-else>
      <el-table
        v-loading="loading && !userRows.length"
        :data="userPager.rows"
        size="small"
        :row-key="userKey"
        :empty-text="view === 'impact' ? '没有会被立即断开的账号' : '没有会被拒绝登录的账号'"
        @sort-change="userSorter.onSortChange"
      >
        <el-table-column label="节点" prop="node_id" min-width="78" sortable="custom">
          <template #default="{ row }"><strong>{{ row.node_id }}</strong></template>
        </el-table-column>
        <el-table-column label="本地账号" prop="username" min-width="104" sortable="custom" />
        <el-table-column label="平台账号" prop="platform_username" min-width="104" sortable="custom">
          <template #default="{ row }">
            <span v-if="row.platform_username">{{ row.platform_username }}</span>
            <span v-else class="muted">-</span>
          </template>
        </el-table-column>
        <el-table-column label="原因" prop="reason" min-width="118" sortable="custom">
          <template #default="{ row }">{{ reasonLabel(row.reason) }}</template>
        </el-table-column>
        <el-table-column label="SSH 会话" prop="ssh_session_now" min-width="86" sortable="custom">
          <template #default="{ row }"><span :class="{ emphasis: row.ssh_session_now, muted: !row.ssh_session_now }">{{ row.ssh_session_now ? "在线" : "-" }}</span></template>
        </el-table-column>
        <el-table-column label="GPU 进程" prop="gpu_processes_now" min-width="88" sortable="custom">
          <template #default="{ row }"><span :class="countClass(row.gpu_processes_now)">{{ row.gpu_processes_now }}</span></template>
        </el-table-column>
        <el-table-column label="进程" prop="processes_now" min-width="76" sortable="custom" />
        <el-table-column label="最近活动" prop="last_seen_at" min-width="134" sortable="custom">
          <template #default="{ row }">{{ row.last_seen_at ? formatServerDateTime(row.last_seen_at) : "-" }}</template>
        </el-table-column>
        <el-table-column label="最近登录" prop="last_login_at" min-width="134" sortable="custom">
          <template #default="{ row }">{{ row.last_login_at ? formatServerDateTime(row.last_login_at) : "-" }}</template>
        </el-table-column>
      </el-table>
      <TablePager :pager="userPager" />
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { Search } from "@element-plus/icons-vue";
import { ApiClient, type SSHGuardDryRunNode, type SSHGuardDryRunResp, type SSHGuardDryRunUser } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { settingsState } from "../../../lib/settingsStore";
import { useClientPager } from "../../../lib/pager";
import { useTableSort } from "../../../lib/tableSort";
import { formatServerDateTime, formatServerHMS, toServerEpochMs } from "../../../lib/time";
import GlassTabs, { type GlassTabItem } from "../../../components/GlassTabs.vue";
import InfoTip from "../../../components/InfoTip.vue";
import TablePager from "../../../components/TablePager.vue";
import { ageText } from "../status/statusFormat";

type DryRunView = "nodes" | "impact" | "refuse";

const DAY_OPTIONS = [7, 14, 30, 60, 90];
const REASON_LABELS: Record<string, string> = {
  not_in_allowlist: "不在允许名单",
  in_denylist: "黑名单",
  exclusive_other: "独占节点非独享用户",
};

const view = ref<DryRunView>("impact");
const days = ref(30);
const keyword = ref("");
const loading = ref(false);
const error = ref("");
const result = ref<SSHGuardDryRunResp | null>(null);
const lastRefreshAt = ref(0);

const rules = computed(() => [
  "按“拦截已生效”推演：节点依次判断豁免名单、黑名单、允许名单；不在允许名单的账号下次登录被拒，当前 SSH 会话会被断开。",
  "允许名单与节点拉取的 users.txt 一致：已绑定账号、白名单、临时用户和未过期的绑定临时放行；独占拦截节点只放行独享用户，白名单 * 放行全部本地账号。",
  `活跃取自节点最近一次上报（上报超过 5 分钟不计入）；最近活动取最近 ${days.value} 天的登录记录与用量汇总。`,
  "最近 401 与策略拉取时间只统计在控制器内存中（最近 1 小时），控制器重启后清零。",
]);

const nodes = computed<SSHGuardDryRunNode[]>(() => result.value?.nodes ?? []);
const generatedAt = computed(() => result.value?.generated_at ?? "");

const viewTabs = computed<GlassTabItem<DryRunView>[]>(() => [
  { key: "impact", label: "立即影响", count: result.value?.would_impact_now.length ?? null },
  { key: "refuse", label: "下次登录拒绝", count: result.value?.would_refuse_next_login.length ?? null },
  { key: "nodes", label: "节点策略", count: result.value ? nodes.value.length : null },
]);

const client = () => new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });

function matches(text: string): boolean {
  const q = keyword.value.trim().toLowerCase();
  return !q || text.toLowerCase().includes(q);
}

const filteredNodes = computed(() => nodes.value.filter((n) => matches(n.node_id)));
const userRows = computed<SSHGuardDryRunUser[]>(() => {
  const source = view.value === "impact" ? result.value?.would_impact_now : result.value?.would_refuse_next_login;
  return (source ?? []).filter((u) => matches([u.node_id, u.username, u.platform_username].join(" ")));
});

function timeValue(value: string | null): number | null {
  if (!value) return null;
  const ms = toServerEpochMs(value);
  return Number.isFinite(ms) ? ms : null;
}

function nodeSortValue(row: SSHGuardDryRunNode, key: string): number | string | null {
  if (key === "guard_state_fetched_at") return timeValue(row.guard_state_fetched_at);
  const value = (row as unknown as Record<string, unknown>)[key];
  if (typeof value === "boolean") return value ? 1 : 0;
  return typeof value === "number" || typeof value === "string" ? value : null;
}

function userSortValue(row: SSHGuardDryRunUser, key: string): number | string | null {
  if (key === "last_seen_at" || key === "last_login_at") return timeValue(row[key]);
  if (key === "reason") return reasonLabel(row.reason);
  const value = (row as unknown as Record<string, unknown>)[key];
  if (typeof value === "boolean") return value ? 1 : 0;
  return typeof value === "number" || typeof value === "string" ? value : null;
}

const nodeSorter = useTableSort(() => filteredNodes.value, nodeSortValue);
const nodePager = useClientPager(() => nodeSorter.rows.value);
const userSorter = useTableSort(() => userRows.value, userSortValue);
const userPager = useClientPager(() => userSorter.rows.value);
watch([keyword, view, nodeSorter.key, nodeSorter.order, userSorter.key, userSorter.order], () => {
  nodePager.reset();
  userPager.reset();
});

function userKey(row: SSHGuardDryRunUser): string {
  return `${row.node_id}/${row.username}`;
}

function reasonLabel(reason: string): string {
  return REASON_LABELS[reason] || reason;
}

function countClass(value: number): Record<string, boolean> {
  return { emphasis: value > 0, muted: !value };
}

function secondsSince(value: string | null): number | null {
  if (!value) return null;
  const ms = toServerEpochMs(value);
  return Number.isFinite(ms) ? Math.max(0, Math.floor((Date.now() - ms) / 1000)) : null;
}

let requestSeq = 0;
async function load(): Promise<void> {
  const seq = ++requestSeq;
  loading.value = true;
  error.value = "";
  try {
    const resp = await client().adminSSHGuardDryRun(days.value);
    if (seq !== requestSeq) return;
    result.value = resp;
    lastRefreshAt.value = Date.now();
  } catch (e: any) {
    if (seq === requestSeq) error.value = e?.message ?? String(e);
  } finally {
    if (seq === requestSeq) loading.value = false;
  }
}

watch(days, () => {
  void load();
});

onMounted(() => {
  void load();
});

defineExpose({ load, loading, lastRefreshAt });
</script>

<style scoped src="../status/statusPanel.css"></style>
<style scoped>
.dry-run { min-width: 0; }
.dry-run-toolbar { display: flex; align-items: center; justify-content: space-between; gap: 10px 14px; flex-wrap: wrap; margin-bottom: 12px; }
.dry-run-title { display: inline-flex; align-items: center; gap: 6px; min-width: 0; }
.dry-run-actions { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.days-select { width: 136px; }
.dry-run-search { width: min(220px, 100%); }
html.is-mobile-ui .dry-run-actions,
html.is-mobile-ui .dry-run-search,
html.is-mobile-ui .days-select { width: 100%; }
</style>
