<template>
  <div class="holiday-panel">
    <el-alert v-if="error" :title="error" type="error" show-icon :closable="false" />

    <el-card class="mode-card">
      <el-switch
        size="large"
        :model-value="data?.holiday_mode_enabled ?? false"
        :loading="savingMode"
        :disabled="!data"
        aria-label="节假日活动总开关"
        @change="(on: any) => setMode(Boolean(on))"
      />
      <span class="mode-name">节假日活动<InfoTip :items="MODE_RULES" :width="330" /></span>
      <div v-if="data" class="mode-now">
        <span v-if="!data.holiday_mode_enabled" class="muted">总开关已关闭，所有活动都不生效</span>
        <template v-else-if="data.active_campaign">
          <el-tag type="success" effect="light" round>生效中</el-tag>
          <strong>{{ data.active_campaign.name }}</strong>
          <span v-for="fact in campaignFacts(data.active_campaign)" :key="fact">{{ fact }}</span>
          <span>{{ `${formatServerMinute(data.active_campaign.end_at)} 结束` }}</span>
        </template>
        <template v-else-if="nextCampaign">
          <el-tag effect="light" round>未开始</el-tag>
          <strong>{{ nextCampaign.name }}</strong>
          <span v-for="fact in campaignFacts(nextCampaign)" :key="fact">{{ fact }}</span>
          <span>{{ `${formatServerMinute(nextCampaign.start_at)} 开始` }}</span>
        </template>
        <span v-else class="muted">没有进行中或即将开始的活动</span>
      </div>
    </el-card>

    <el-card>
      <template #header>
        <div class="card-head">
          <span class="card-title">推荐节日<InfoTip :items="PRESET_RULES" :width="330" /></span>
          <GlassTabs v-model="presetGroup" size="small" :items="PRESET_GROUPS" aria-label="节日分类" />
        </div>
      </template>
      <div class="preset-grid">
        <button v-for="preset in shownPresets" :key="preset.key" type="button" class="preset" :title="windowTitle(preset)" @click="openPreset(preset)">
          <span class="preset-line">
            <strong>{{ preset.name }}</strong>
            <em v-if="campaignOf(preset)" class="is-created">已创建</em>
            <em v-else>{{ distanceText(preset) }}</em>
          </span>
          <span class="preset-window">{{ shortWindow(preset) }}</span>
        </button>
      </div>
    </el-card>

    <el-card>
      <template #header>
        <div class="card-head">
          <span class="card-title">活动列表<InfoTip :items="LIST_RULES" :width="330" /></span>
          <el-button type="primary" :disabled="!data" @click="dialogRef?.open()">
            <el-icon><Plus /></el-icon>
            <span>自定义活动</span>
          </el-button>
        </div>
      </template>

      <el-table v-if="!isMobile" v-loading="loading && !data" :data="pager.rows" row-key="id" empty-text="暂无活动">
        <el-table-column label="状态" width="104">
          <template #default="{ row }"><el-tag round effect="light" :type="statusOf(row).tag">{{ statusOf(row).label }}</el-tag></template>
        </el-table-column>
        <el-table-column label="活动" min-width="170">
          <template #default="{ row }">
            <div class="cell-name">{{ row.name }}</div>
            <div v-if="row.note" class="cell-sub two-lines" translate="no" :title="row.note">{{ row.note }}</div>
          </template>
        </el-table-column>
        <el-table-column label="时间" width="178">
          <template #default="{ row }">
            <div class="number-text">{{ formatServerMinute(row.start_at) }}</div>
            <div class="number-text cell-sub">{{ `至 ${formatServerMinute(row.end_at)}` }}</div>
          </template>
        </el-table-column>
        <el-table-column label="GPU/CPU 折扣" width="118">
          <template #default="{ row }"><span :class="{ muted: !row.discount_enabled }">{{ row.discount_enabled ? holidayDiscountText(row.discount_rate) : "-" }}</span></template>
        </el-table-column>
        <el-table-column label="自动审批" width="122">
          <template #default="{ row }"><span :class="{ muted: !row.auto_approve_points_requests }">{{ approvalText(row) }}</span></template>
        </el-table-column>
        <el-table-column label="页面特效" width="100">
          <template #default="{ row }"><span :class="{ muted: effectOf(row) === 'none' }">{{ effectText(row) }}</span></template>
        </el-table-column>
        <el-table-column label="启用" width="70">
          <template #default="{ row }">
            <el-switch :model-value="row.enabled" size="small" :loading="togglingId === row.id" aria-label="启用" @change="(on: any) => setEnabled(row, Boolean(on))" />
          </template>
        </el-table-column>
        <el-table-column label="操作" width="176">
          <template #default="{ row }">
            <div class="row-actions">
              <el-button link type="primary" @click="auditRef?.open(row)">审计明细</el-button>
              <el-button link type="primary" @click="dialogRef?.open({ campaign: row })">编辑</el-button>
              <el-button link type="danger" @click="remove(row)">删除</el-button>
            </div>
          </template>
        </el-table-column>
      </el-table>

      <template v-else>
        <div v-if="!campaigns.length" class="mobile-empty-box">{{ loading ? "加载中" : "暂无活动" }}</div>
        <div class="mobile-card-list">
          <div v-for="row in pager.rows" :key="row.id" class="mobile-item-card">
            <div class="mobile-item-head">
              <div class="mobile-item-title">
                <strong>{{ row.name }}</strong>
                <el-tag size="small" round effect="light" :type="statusOf(row).tag">{{ statusOf(row).label }}</el-tag>
              </div>
              <el-switch :model-value="row.enabled" size="small" :loading="togglingId === row.id" aria-label="启用" @change="(on: any) => setEnabled(row, Boolean(on))" />
            </div>
            <div class="mobile-item-kv">
              <span class="number-text">{{ `${formatServerMinute(row.start_at)} 至 ${formatServerMinute(row.end_at)}` }}</span>
              <span v-for="fact in campaignFacts(row)" :key="fact">{{ fact }}</span>
            </div>
            <div v-if="row.note" class="mobile-item-sub" translate="no">{{ row.note }}</div>
            <div class="mobile-item-actions">
              <el-button size="small" @click="auditRef?.open(row)">审计明细</el-button>
              <el-button size="small" type="primary" plain @click="dialogRef?.open({ campaign: row })">编辑</el-button>
              <el-button size="small" type="danger" plain @click="remove(row)">删除</el-button>
            </div>
          </div>
        </div>
      </template>
      <TablePager :pager="pager" />
    </el-card>

    <HolidayCampaignDialog ref="dialogRef" :presets="data?.presets ?? []" @saved="changed" />
    <HolidayAuditDrawer ref="auditRef" />
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { ElMessage, ElMessageBox } from "element-plus";
import { Plus } from "@element-plus/icons-vue";
import { ApiClient, type AdminHolidaysResp, type HolidayCampaign, type HolidayPreset } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { deviceState } from "../../../lib/device";
import { holidayDiscountText, holidayEffectLabel, refreshHoliday, resolveHolidayEffect } from "../../../lib/holiday";
import { useClientPager } from "../../../lib/pager";
import { settingsState } from "../../../lib/settingsStore";
import { formatServerDate, formatServerDateTime, formatServerMinute, getServerTodayDateText, toServerEpochMs } from "../../../lib/time";
import GlassTabs, { type GlassTabItem } from "../../../components/GlassTabs.vue";
import InfoTip from "../../../components/InfoTip.vue";
import TablePager from "../../../components/TablePager.vue";
import HolidayAuditDrawer from "./HolidayAuditDrawer.vue";
import HolidayCampaignDialog from "./HolidayCampaignDialog.vue";

type PresetGroup = "soon" | HolidayPreset["group"];

const MODE_RULES = [
  "关闭后所有活动的折扣、自动审批与页面特效立即停用，重新开启后恢复。",
  "折扣看节点上报时间是否在活动时段内，总开关与倍率以计费时的设置为准。",
  "已启用的活动时间不能重叠，同一时刻只有一个活动生效。",
];
const PRESET_RULES = [
  "点击后填好名称、时间、半价与特效，保存前都可以修改。",
  "每个节日给出最近一次还没结束的时间；农历节日、清明与冬至的日期表到 2030 年为止。",
  "清明、端午、中秋按含当天的 3 天推算，实际放假以学校通知为准。",
];
const LIST_RULES = [
  "启停、修改与删除立即生效，已产生的计费和已通过的申请不变。",
  "活动结束后，向订阅了「节假日活动总结」的通知通道发送一次总结；之后不能再改时间、折扣与审批规则。",
  "删除的活动不会发送总结。",
];
const PRESET_GROUPS: GlassTabItem<PresetGroup>[] = [
  { key: "soon", label: "近期" },
  { key: "statutory", label: "法定假日" },
  { key: "traditional", label: "传统节日" },
  { key: "festival", label: "其他节日" },
  { key: "campus", label: "校园" },
];
const SOON_COUNT = 8;

const isMobile = computed(() => deviceState.isMobile);
const data = ref<AdminHolidaysResp | null>(null);
const loading = ref(false);
const error = ref("");
const savingMode = ref(false);
const togglingId = ref(0);
const presetGroup = ref<PresetGroup>("soon");
const dialogRef = ref<InstanceType<typeof HolidayCampaignDialog> | null>(null);
const auditRef = ref<InstanceType<typeof HolidayAuditDrawer> | null>(null);

const campaigns = computed(() => data.value?.campaigns ?? []);
const pager = useClientPager(() => campaigns.value);
// The list is sorted by start time, latest first.
const nextCampaign = computed(() => [...campaigns.value].reverse().find((row) => row.status === "upcoming"));
const shownPresets = computed(() => {
  const presets = data.value?.presets ?? [];
  return presetGroup.value === "soon" ? presets.slice(0, SOON_COUNT) : presets.filter((preset) => preset.group === presetGroup.value);
});

function client() {
  return new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
}

function errorText(e: any): string {
  return e?.message ?? String(e);
}

function statusOf(row: HolidayCampaign): { label: string; tag: "success" | "primary" | "info" | "warning" } {
  if (row.status === "active") return { label: "生效中", tag: "success" };
  if (row.status === "upcoming") return { label: "未开始", tag: "primary" };
  if (row.status === "ended") return { label: "已结束", tag: "info" };
  return row.enabled ? { label: "总开关关闭", tag: "warning" } : { label: "已停用", tag: "info" };
}

function approvalText(row: HolidayCampaign): string {
  if (!row.auto_approve_points_requests) return "-";
  return row.auto_approve_max_amount > 0 ? `单笔 ≤ ${row.auto_approve_max_amount}` : "不限额";
}

function effectOf(row: HolidayCampaign) {
  return resolveHolidayEffect(row.atmosphere_effect, data.value?.presets.find((preset) => preset.key === row.preset_key));
}

function effectText(row: HolidayCampaign): string {
  const effect = effectOf(row);
  return effect === "none" ? "-" : holidayEffectLabel(effect);
}

function campaignFacts(row: HolidayCampaign): string[] {
  const facts: string[] = [];
  if (row.discount_enabled) facts.push(`GPU/CPU ${holidayDiscountText(row.discount_rate)}`);
  if (row.auto_approve_points_requests) {
    facts.push(row.auto_approve_max_amount > 0 ? `自动审批单笔 ≤ ${row.auto_approve_max_amount}` : "自动审批不限额");
  }
  if (effectOf(row) !== "none") facts.push(effectText(row));
  return facts;
}

// ---------- Presets ----------

function windowTitle(preset: HolidayPreset): string {
  return `${formatServerDateTime(preset.start_at)} – ${formatServerDateTime(preset.end_at)}`;
}

// "12-24 18:00 – 01-03": the start time only when it is not midnight, one date for one day.
function shortWindow(preset: HolidayPreset): string {
  const start = formatServerMinute(preset.start_at).slice(5);
  const from = start.endsWith(" 00:00") ? start.slice(0, 5) : start;
  const to = formatServerDate(preset.end_at).slice(5);
  return from === to ? from : `${from} – ${to}`;
}

function distanceText(preset: HolidayPreset): string {
  if (toServerEpochMs(preset.start_at) <= Date.now()) return "进行中";
  const days = Math.round((Date.parse(formatServerDate(preset.start_at)) - Date.parse(getServerTodayDateText())) / 86_400_000);
  if (days <= 0) return "今天";
  return days === 1 ? "明天" : `${days} 天后`;
}

function campaignOf(preset: HolidayPreset): HolidayCampaign | undefined {
  return campaigns.value.find(
    (row) =>
      row.preset_key === preset.key &&
      toServerEpochMs(row.start_at) < toServerEpochMs(preset.end_at) &&
      toServerEpochMs(preset.start_at) < toServerEpochMs(row.end_at),
  );
}

function openPreset(preset: HolidayPreset) {
  const campaign = campaignOf(preset);
  dialogRef.value?.open(campaign ? { campaign } : { preset });
}

// ---------- Requests ----------

let requestSeq = 0;
async function load(): Promise<void> {
  const seq = ++requestSeq;
  loading.value = true;
  try {
    const resp = await client().adminHolidays();
    if (seq !== requestSeq) return;
    data.value = resp;
    error.value = "";
  } catch (e) {
    if (seq === requestSeq) error.value = errorText(e);
  } finally {
    if (seq === requestSeq) loading.value = false;
  }
}

// Also updates the effect and the discount shown to this account.
async function changed(): Promise<void> {
  await Promise.all([load(), refreshHoliday().catch(() => undefined)]);
}

async function setMode(on: boolean) {
  savingMode.value = true;
  try {
    await client().adminSetHolidayMode(on);
    await changed();
  } catch (e) {
    ElMessage.error(errorText(e));
  } finally {
    savingMode.value = false;
  }
}

async function setEnabled(row: HolidayCampaign, enabled: boolean) {
  togglingId.value = row.id;
  try {
    await client().adminUpdateHolidayCampaign(row.id, { enabled });
    await changed();
  } catch (e) {
    ElMessage.error(errorText(e));
  } finally {
    togglingId.value = 0;
  }
}

async function remove(row: HolidayCampaign) {
  try {
    await ElMessageBox.confirm("删除后立即失效，并且不会发送活动总结。已产生的计费和已通过的申请不变。", `删除「${row.name}」？`, {
      type: "warning",
      confirmButtonText: "删除",
      cancelButtonText: "取消",
    });
  } catch {
    return;
  }
  try {
    await client().adminDeleteHolidayCampaign(row.id);
    ElMessage.success("活动已删除");
    await changed();
  } catch (e) {
    ElMessage.error(errorText(e));
  }
}

onMounted(() => {
  void load();
});

defineExpose({ load, loading });
</script>

<style scoped>
.holiday-panel { display: flex; flex-direction: column; gap: 16px; min-width: 0; }
.muted { color: #94a3b8; }
.number-text { font-variant-numeric: tabular-nums; }

.mode-card :deep(.el-card__body) { display: flex; align-items: center; gap: 8px 14px; flex-wrap: wrap; min-height: 64px; padding: 10px 18px; }
.mode-name { display: inline-flex; align-items: center; color: #0f172a; font-size: 16px; font-weight: 700; }
.mode-now { display: flex; align-items: center; gap: 4px 12px; flex-wrap: wrap; margin-left: auto; color: #475569; font-size: 13.5px; font-variant-numeric: tabular-nums; }
.mode-now strong { color: #0f172a; }

.card-head { display: flex; align-items: center; justify-content: space-between; gap: 10px 12px; flex-wrap: wrap; }
.card-title { display: inline-flex; align-items: center; color: #0f172a; font-weight: 700; }

.preset-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(200px, 1fr)); gap: 10px; }
.preset {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
  padding: 10px 13px;
  border: 1px solid #dbe3ef;
  border-radius: 11px;
  background: rgba(255, 255, 255, .72);
  font: inherit;
  text-align: left;
  cursor: pointer;
  transition: border-color .16s ease, box-shadow .16s ease;
}
.preset:hover { border-color: #93b4e8; box-shadow: 0 4px 12px rgba(37, 99, 235, .1); }
.preset-line { display: flex; align-items: baseline; justify-content: space-between; gap: 8px; }
.preset strong { min-width: 0; color: #0f172a; font-size: 14px; font-weight: 650; }
.preset em { flex: none; color: #64748b; font-size: 12px; font-style: normal; font-variant-numeric: tabular-nums; }
.preset em.is-created { color: #15803d; }
.preset-window { color: #94a3b8; font-size: 12px; font-variant-numeric: tabular-nums; }

.cell-name { color: #0f172a; font-weight: 650; overflow-wrap: anywhere; }
.cell-sub { margin-top: 2px; color: #64748b; font-size: 12px; }
.two-lines { display: -webkit-box; overflow: hidden; overflow-wrap: anywhere; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
.row-actions { display: flex; align-items: center; gap: 10px; }
.row-actions .el-button + .el-button { margin-left: 0; }

html.is-mobile-ui .holiday-panel { gap: 12px; }
html.is-mobile-ui .mode-now { margin-left: 0; }
html.is-mobile-ui .preset-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; }
html.is-mobile-ui .preset { padding: 9px 11px; }
</style>
