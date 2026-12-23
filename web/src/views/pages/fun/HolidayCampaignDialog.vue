<template>
  <el-dialog v-model="visible" :title="editing ? '编辑活动' : '新建活动'" width="min(720px, 94vw)" top="6vh" append-to-body :close-on-click-modal="false">
    <el-alert v-if="locked" class="locked" type="info" show-icon :closable="false" title="活动总结已发送，只能修改名称、页面特效、启用状态与备注" />
    <el-form label-position="top" class="compact-form" @submit.prevent>
      <div class="field-grid">
        <el-form-item class="wide" required>
          <template #label>活动名称<InfoTip :content="NAME_RULE" /></template>
          <el-input v-model="draft.name" maxlength="60" show-word-limit />
        </el-form-item>
        <el-form-item required>
          <template #label>开始时间<InfoTip :items="WINDOW_RULES" /></template>
          <el-date-picker v-model="draft.start_at" type="datetime" :format="TIME_FORMAT" :value-format="TIME_FORMAT" :clearable="false" :disabled="locked" aria-label="开始时间" />
        </el-form-item>
        <el-form-item label="结束时间" required>
          <el-date-picker
            v-model="draft.end_at"
            type="datetime"
            :format="TIME_FORMAT"
            :value-format="TIME_FORMAT"
            :default-time="END_OF_DAY"
            :clearable="false"
            :disabled="locked"
            aria-label="结束时间"
          />
        </el-form-item>
      </div>

      <div class="rules">
        <div class="rule">
          <span class="rule-name">GPU/CPU 折扣<InfoTip :items="DISCOUNT_RULES" :width="320" /></span>
          <el-switch v-model="draft.discount_enabled" :disabled="locked" aria-label="GPU/CPU 折扣" />
          <div v-if="draft.discount_enabled" class="rule-body">
            <el-radio-group v-model="draft.discount_rate" :disabled="locked" size="small" aria-label="常用折扣">
              <el-radio-button :value="0.5">半价</el-radio-button>
              <el-radio-button :value="0.7">七折</el-radio-button>
              <el-radio-button :value="0">免费</el-radio-button>
            </el-radio-group>
            <el-input-number v-model="draft.discount_rate" :min="0" :max="1" :step="0.05" :precision="2" :disabled="locked" size="small" aria-label="计费倍率" />
          </div>
        </div>
        <div class="rule">
          <span class="rule-name">自动审批积分申请<InfoTip :items="APPROVAL_RULES" :width="340" /></span>
          <el-switch v-model="draft.auto_approve_points_requests" :disabled="locked" aria-label="自动审批积分申请" />
          <div v-if="draft.auto_approve_points_requests" class="rule-body">
            <span class="muted">{{ draft.auto_approve_max_amount ? "单笔上限" : "单笔上限（0 为不限）" }}</span>
            <el-input-number v-model="draft.auto_approve_max_amount" :min="0" :max="100000" :step="100" :precision="0" :disabled="locked" size="small" aria-label="单笔上限" />
          </div>
        </div>
        <div class="rule">
          <span class="rule-name">页面特效<InfoTip :content="EFFECT_RULE" /></span>
          <div class="rule-body effect-body">
            <el-select v-model="draft.atmosphere_effect" aria-label="页面特效">
              <el-option v-for="effect in HOLIDAY_EFFECTS" :key="effect" :value="effect" :label="effectOption(effect)" />
            </el-select>
            <el-button size="small" :disabled="resolvedEffect === 'none'" @click="preview">预览</el-button>
          </div>
        </div>
        <div class="rule">
          <span class="rule-name">启用</span>
          <el-switch v-model="draft.enabled" aria-label="启用" />
        </div>
      </div>

      <el-form-item label="备注（仅管理员可见）">
        <el-input v-model="draft.note" type="textarea" :rows="2" maxlength="500" show-word-limit />
      </el-form-item>
    </el-form>

    <template #footer>
      <el-button @click="visible = false">取消</el-button>
      <el-button type="primary" :loading="saving" @click="save">{{ editing ? "保存" : "创建" }}</el-button>
    </template>
  </el-dialog>
</template>

<script setup lang="ts">
import { computed, reactive, ref } from "vue";
import { ElMessage } from "element-plus";
import { ApiClient, type HolidayCampaign, type HolidayCampaignPayload, type HolidayEffect, type HolidayPreset } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { HOLIDAY_EFFECTS, holidayEffectLabel, holidayState, previewEffect, resolveHolidayEffect } from "../../../lib/holiday";
import { settingsState } from "../../../lib/settingsStore";
import { formatServerDateTime } from "../../../lib/time";
import InfoTip from "../../../components/InfoTip.vue";

const props = defineProps<{ presets: HolidayPreset[] }>();
const emit = defineEmits<{ (e: "saved"): void }>();

const NAME_RULE = "用户会在积分页的活动横幅和积分记录里看到这个名称。";
const WINDOW_RULES = ["按北京时间填写，结束时刻本身不计入活动。", "已启用的活动时间不能重叠。"];
const DISCOUNT_RULES = ["活动期间 GPU 与 CPU 费用同乘这个倍率：0.5 为半价，0 为免费。", "按节点上报时间计费，延迟到达的上报也按当时的活动计算。"];
const APPROVAL_RULES = [
  "只有管理员能看到这条规则，用户看到的是普通的审批通过。",
  "只处理通用积分申请，通过后记为「临时假期积分」，计入通用积分并随月初重置；节点专属积分仍需人工审批。",
  "上限按单笔计算，不限制申请次数；超过上限的申请照常等待审批。",
];
const EFFECT_RULE = "显示在所有登录用户的页面上，不影响点击；每个人都可以在页面右上角关闭。";
const TIME_FORMAT = "YYYY-MM-DD HH:mm:ss";
const END_OF_DAY = new Date(2000, 0, 1, 23, 59, 59);

const visible = ref(false);
const saving = ref(false);
const editing = ref<HolidayCampaign | null>(null);
const locked = computed(() => Boolean(editing.value?.summary_sent_at));

// An emptied number field holds undefined.
type Draft = Omit<HolidayCampaignPayload, "discount_rate" | "auto_approve_max_amount"> & {
  discount_rate: number | undefined;
  auto_approve_max_amount: number | undefined;
};

function emptyDraft(): Draft {
  return {
    name: "",
    preset_key: "",
    start_at: "",
    end_at: "",
    enabled: true,
    discount_enabled: true,
    discount_rate: 0.5,
    auto_approve_points_requests: false,
    auto_approve_max_amount: 0,
    atmosphere_effect: "auto",
    note: "",
  };
}

const draft = reactive<Draft>(emptyDraft());
const preset = computed(() => props.presets.find((item) => item.key === draft.preset_key));
const resolvedEffect = computed(() => resolveHolidayEffect(draft.atmosphere_effect, preset.value));

function effectOption(effect: HolidayEffect): string {
  if (effect !== "auto") return holidayEffectLabel(effect);
  return `自动（${holidayEffectLabel(resolveHolidayEffect("auto", preset.value))}）`;
}

function open(source: { campaign?: HolidayCampaign; preset?: HolidayPreset } = {}) {
  editing.value = source.campaign ?? null;
  Object.assign(draft, emptyDraft());
  const from = source.campaign ?? source.preset;
  if (from) {
    Object.assign(draft, {
      name: from.name,
      start_at: formatServerDateTime(from.start_at),
      end_at: formatServerDateTime(from.end_at),
      discount_rate: from.discount_rate,
    });
  }
  if (source.preset) draft.preset_key = source.preset.key;
  if (source.campaign) {
    const { preset_key, enabled, discount_enabled, auto_approve_points_requests, auto_approve_max_amount, atmosphere_effect, note } = source.campaign;
    Object.assign(draft, { preset_key, enabled, discount_enabled, auto_approve_points_requests, auto_approve_max_amount, atmosphere_effect, note });
  }
  visible.value = true;
}

function preview() {
  if (resolvedEffect.value === "none") return;
  if (holidayState.reducedMotion) {
    ElMessage.info("系统设置了减少动态效果，这里不播放特效");
    return;
  }
  previewEffect(resolvedEffect.value);
}

async function save() {
  const name = draft.name.trim();
  if (!name) return void ElMessage.warning("请填写活动名称");
  if (!draft.start_at || !draft.end_at) return void ElMessage.warning("请选择开始时间和结束时间");
  if (draft.discount_rate === undefined || draft.discount_rate === null) return void ElMessage.warning("请填写计费倍率");
  const payload: HolidayCampaignPayload = {
    ...draft,
    name,
    discount_rate: draft.discount_rate,
    auto_approve_max_amount: draft.auto_approve_max_amount ?? 0,
  };
  saving.value = true;
  try {
    const client = new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
    if (editing.value) await client.adminUpdateHolidayCampaign(editing.value.id, payload);
    else await client.adminCreateHolidayCampaign(payload);
    ElMessage.success(editing.value ? "活动已保存" : "活动已创建");
    visible.value = false;
    emit("saved");
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    saving.value = false;
  }
}

defineExpose({ open });
</script>

<style scoped src="../notifications/compactForm.css"></style>
<style scoped>
.muted { color: #64748b; font-size: 12.5px; }
.locked { margin-bottom: 14px; }
.field-grid :deep(.el-date-editor) { width: 100%; }

.rules { margin: 16px 0; border: 1px solid rgba(203, 213, 225, .6); border-radius: 11px; background: rgba(248, 250, 252, .6); }
.rule { display: flex; align-items: center; gap: 8px 14px; flex-wrap: wrap; min-height: 50px; padding: 6px 14px; }
.rule + .rule { border-top: 1px solid rgba(226, 232, 240, .9); }
.rule-name { display: inline-flex; align-items: center; flex: 0 0 168px; color: #475569; font-size: 14px; font-weight: 600; }
.rule-body { display: flex; align-items: center; gap: 8px 12px; flex-wrap: wrap; margin-left: auto; }
.rule-body .el-input-number { width: 148px; min-width: 0; }
.effect-body { margin-left: 0; }
.effect-body .el-select { width: 210px; }

html.is-mobile-ui .rule-name { flex: 1 1 auto; }
html.is-mobile-ui .rule-body { flex: 1 0 100%; justify-content: space-between; margin-left: 0; }
html.is-mobile-ui .rule-body .el-input-number { width: 148px !important; }
html.is-mobile-ui .effect-body .el-select { flex: 1; width: auto; }
</style>
