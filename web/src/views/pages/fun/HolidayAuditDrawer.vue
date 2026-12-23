<template>
  <el-drawer v-model="visible" :title="`审计明细：${campaign?.name ?? ''}`" size="min(860px, 94vw)" append-to-body destroy-on-close>
    <div v-loading="loading && !audit" class="audit">
      <el-alert v-if="error" :title="error" type="error" show-icon :closable="false" />
      <template v-if="audit">
        <div class="audit-meta">
          <span>{{ `${formatServerMinute(audit.campaign.start_at)} 至 ${formatServerMinute(audit.campaign.end_at)}` }}</span>
          <span v-if="audit.campaign.summary_sent_at">{{ `总结已发送 ${formatServerMinute(audit.campaign.summary_sent_at)}` }}</span>
          <span v-else>总结未发送</span>
        </div>
        <section class="ops-metric-grid">
          <article class="ops-metric-card ops-tone-blue">
            <span>自动审批</span>
            <strong>{{ audit.summary.request_count }}<small>笔</small></strong>
            <small>{{ `${audit.summary.unique_users} 人` }}</small>
          </article>
          <article class="ops-metric-card ops-tone-green">
            <span>临时假期积分</span>
            <strong>{{ points(audit.summary.approved_points) }}</strong>
          </article>
          <article class="ops-metric-card ops-tone-violet">
            <span>活动期间计费<InfoTip :items="BILLED_RULES" :width="300" /></span>
            <strong>{{ audit.summary.usage_from ? points(audit.summary.billed_cost) : "-" }}</strong>
            <small v-if="audit.summary.usage_to && audit.campaign.status === 'active'">{{ `截至 ${formatServerMinute(audit.summary.usage_to)}` }}</small>
          </article>
          <article class="ops-metric-card ops-tone-amber">
            <span>约优惠<InfoTip :items="SAVED_RULES" :width="300" /></span>
            <strong>{{ audit.summary.usage_from && audit.summary.estimated_saved !== null ? points(audit.summary.estimated_saved) : "-" }}</strong>
          </article>
        </section>

        <GlassTabs v-model="view" size="small" :items="views" aria-label="审计明细" />
        <template v-if="!isMobile">
          <el-table v-if="view === 'users'" :data="usersPager.rows" size="small" row-key="username" empty-text="没有自动通过的积分申请">
            <el-table-column label="用户" min-width="220">
              <template #default="{ row }"><strong>{{ row.username }}</strong><span v-if="row.real_name" class="muted" translate="no">{{ ` ${row.real_name}` }}</span></template>
            </el-table-column>
            <el-table-column prop="request_count" label="笔数" width="110" align="right" />
            <el-table-column label="临时假期积分" width="160" align="right">
              <template #default="{ row }">{{ points(row.approved_points) }}</template>
            </el-table-column>
          </el-table>
          <el-table v-else :data="requestsPager.rows" size="small" row-key="request_id" empty-text="没有自动通过的积分申请">
            <el-table-column label="编号" width="76">
              <template #default="{ row }">{{ `#${row.request_id}` }}</template>
            </el-table-column>
            <el-table-column label="通过时间" width="142">
              <template #default="{ row }">{{ formatServerMinute(row.reviewed_at || row.created_at) }}</template>
            </el-table-column>
            <el-table-column label="用户" min-width="130">
              <template #default="{ row }">
                <strong>{{ row.username }}</strong>
                <div v-if="row.real_name" class="muted" translate="no">{{ row.real_name }}</div>
              </template>
            </el-table-column>
            <el-table-column label="积分" width="104" align="right">
              <template #default="{ row }">{{ points(row.approved_amount ?? row.requested_amount) }}</template>
            </el-table-column>
            <el-table-column label="用途与理由" min-width="230">
              <template #default="{ row }">
                <div>{{ row.category || "-" }}</div>
                <div class="muted reason" translate="no">{{ row.reason }}</div>
              </template>
            </el-table-column>
          </el-table>
        </template>
        <template v-else>
          <div v-if="!audit.requests.length" class="mobile-empty-box">没有自动通过的积分申请</div>
          <div v-else-if="view === 'users'" class="mobile-card-list">
            <div v-for="row in usersPager.rows" :key="row.username" class="mobile-item-card mobile-item-head">
              <div class="mobile-item-title"><strong>{{ row.username }}</strong><span v-if="row.real_name" class="muted" translate="no">{{ row.real_name }}</span></div>
              <span class="number">{{ `${row.request_count} 笔，${points(row.approved_points)} 积分` }}</span>
            </div>
          </div>
          <div v-else class="mobile-card-list">
            <div v-for="row in requestsPager.rows" :key="row.request_id" class="mobile-item-card">
              <div class="mobile-item-head">
                <div class="mobile-item-title"><strong>{{ row.username }}</strong><span v-if="row.real_name" class="muted" translate="no">{{ row.real_name }}</span></div>
                <strong class="number">{{ points(row.approved_amount ?? row.requested_amount) }}</strong>
              </div>
              <div class="mobile-item-kv">
                <span>{{ `#${row.request_id}` }}</span>
                <span>{{ formatServerMinute(row.reviewed_at || row.created_at) }}</span>
                <span>{{ row.category }}</span>
              </div>
              <div class="mobile-item-sub" translate="no">{{ row.reason }}</div>
            </div>
          </div>
        </template>
        <TablePager v-if="view === 'users'" :pager="usersPager" />
        <TablePager v-else :pager="requestsPager" />
      </template>
    </div>
  </el-drawer>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { ApiClient, type HolidayAuditResp, type HolidayCampaign } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { deviceState } from "../../../lib/device";
import { useClientPager } from "../../../lib/pager";
import { settingsState } from "../../../lib/settingsStore";
import { formatServerMinute } from "../../../lib/time";
import GlassTabs, { type GlassTabItem } from "../../../components/GlassTabs.vue";
import InfoTip from "../../../components/InfoTip.vue";
import TablePager from "../../../components/TablePager.vue";

type AuditView = "users" | "requests";

const BILLED_RULES = ["活动时段内全部节点与用户的用量计费合计。", "已按保留期删除的用量记录不计入。"];
const SAVED_RULES = ["按计费 ÷ 倍率 − 计费估算；免费活动没有计费，无法估算。", "中途改过倍率、停用过活动或关过总开关时不准确。"];

const isMobile = computed(() => deviceState.isMobile);
const visible = ref(false);
const loading = ref(false);
const error = ref("");
const campaign = ref<HolidayCampaign | null>(null);
const audit = ref<HolidayAuditResp | null>(null);
const view = ref<AuditView>("users");
const usersPager = useClientPager(() => audit.value?.summary.users);
const requestsPager = useClientPager(() => audit.value?.requests);
const views = computed<GlassTabItem<AuditView>[]>(() => [
  { key: "users", label: "按用户", count: audit.value?.summary.unique_users },
  { key: "requests", label: "积分申请", count: audit.value?.summary.request_count },
]);

function points(value: number): string {
  return Number(value || 0).toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
}

let requestSeq = 0;
async function open(row: HolidayCampaign) {
  const seq = ++requestSeq;
  campaign.value = row;
  audit.value = null;
  error.value = "";
  view.value = "users";
  usersPager.reset();
  requestsPager.reset();
  visible.value = true;
  loading.value = true;
  try {
    const resp = await new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken }).adminHolidayAudit(row.id);
    if (seq === requestSeq) audit.value = resp;
  } catch (e: any) {
    if (seq === requestSeq) error.value = e?.message ?? String(e);
  } finally {
    if (seq === requestSeq) loading.value = false;
  }
}

defineExpose({ open });
</script>

<style scoped>
.audit { display: flex; flex-direction: column; align-items: stretch; gap: 14px; min-height: 160px; }
.audit > .glass-tabs { align-self: flex-start; }
.audit-meta { display: flex; flex-wrap: wrap; gap: 4px 18px; color: #64748b; font-size: 13px; font-variant-numeric: tabular-nums; }
.muted { color: #94a3b8; font-size: 12.5px; }
.number { flex: none; color: #0f172a; font-size: 13px; font-variant-numeric: tabular-nums; }
.reason { overflow-wrap: anywhere; }
</style>
