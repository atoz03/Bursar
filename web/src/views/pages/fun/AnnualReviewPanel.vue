<template>
  <div class="annual-review-panel">
    <el-alert v-if="error" :title="error" type="error" show-icon :closable="false" />

    <el-card class="mode-card">
      <div class="mode-row">
        <el-switch
          size="large"
          :model-value="data?.enabled ?? false"
          :loading="savingEnabled"
          :disabled="!data"
          aria-label="开放年度回顾"
          @change="(on: any) => setEnabled(Boolean(on))"
        />
        <span class="mode-name">开放年度回顾<InfoTip :items="SETTINGS_RULES" :width="340" /></span>
        <el-tag v-if="data" :type="data.enabled ? 'success' : 'info'" effect="light" round>
          {{ data.enabled ? "已开放" : "未开放" }}
        </el-tag>
        <span v-if="data" class="mode-hint">
          {{ data.enabled ? `用户可见 ${data.year} 年回顾` : "关闭后用户看不到入口，也打不开回顾页面" }}
        </span>
      </div>
    </el-card>

    <el-card>
      <template #header>
        <div class="card-head">
          <span class="card-title">年度与寄语<InfoTip :items="CONTENT_RULES" :width="340" /></span>
        </div>
      </template>

      <div class="form-grid">
        <div class="form-row">
          <label class="form-label">开放年份</label>
          <el-select
            :model-value="data?.year"
            :disabled="!data || savingYear"
            style="width: 160px"
            aria-label="开放年份"
            @change="(year: any) => setYear(Number(year))"
          >
            <el-option v-for="item in yearOptions" :key="item.year" :label="`${item.year} 年`" :value="item.year" />
          </el-select>
          <span v-if="data" class="year-stats">
            <template v-if="data.stats.active_users > 0">
              活跃用户 <strong>{{ data.stats.active_users }}</strong> 人
              <span class="muted">（{{ `${data.stats.data_from} 至 ${data.stats.data_to}` }}）</span>
            </template>
            <span v-else class="muted">该年份暂无用量数据</span>
          </span>
        </div>

        <div class="form-row form-row-top">
          <label class="form-label">年度寄语</label>
          <div class="greeting-editor">
            <el-input
              v-model="draftGreeting"
              type="textarea"
              :rows="3"
              :maxlength="GREETING_MAX"
              show-word-limit
              resize="none"
              placeholder="写给所有用户的一句话，留空则不显示"
            />
            <div class="greeting-actions">
              <span class="muted">显示在回顾封面与结尾卡片</span>
              <el-button type="primary" :loading="savingGreeting" :disabled="!data || !greetingDirty" @click="saveGreeting">
                保存寄语
              </el-button>
            </div>
          </div>
        </div>
      </div>
    </el-card>

    <el-card>
      <template #header>
        <div class="card-head">
          <span class="card-title">预览任意账号<InfoTip :items="PREVIEW_RULES" :width="340" /></span>
        </div>
      </template>
      <div class="preview-row">
        <el-select
          v-model="previewUsername"
          filterable
          clearable
          allow-create
          default-first-option
          :loading="usersLoading"
          placeholder="用户名，留空预览当前管理员"
          aria-label="预览用户名"
          style="width: 260px"
        >
          <el-option
            v-for="u in previewUserOptions"
            :key="u.username"
            :label="u.label"
            :value="u.username"
          />
        </el-select>
        <el-select v-model="previewYear" style="width: 130px" aria-label="预览年份">
          <el-option v-for="item in yearOptions" :key="item.year" :label="`${item.year} 年`" :value="item.year" />
        </el-select>
        <el-button type="primary" plain :disabled="!data" @click="openPreview">
          <el-icon><View /></el-icon>
          <span>预览</span>
        </el-button>
        <span class="muted">未开放时也可以预览</span>
      </div>
    </el-card>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { ElMessage } from "element-plus";
import { View } from "@element-plus/icons-vue";
import { useRouter } from "vue-router";
import { ApiClient, type AdminAnnualReviewSettingsResp, type PointsUser } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { settingsState } from "../../../lib/settingsStore";
import InfoTip from "../../../components/InfoTip.vue";

const GREETING_MAX = 200;
const SETTINGS_RULES = [
  "开放后，用户在侧栏、搜索和积分页看到「年度回顾」入口，可打开自己的年度故事卡片。",
  "关闭后入口隐藏，直接访问页面也会提示暂未开放；管理员仍可在下方预览。",
  "年份与寄语保存后立即生效，跨年不会自动切换，需要管理员手动改年份。",
];
const CONTENT_RULES = [
  "时长、积分、活跃日与连续天数来自每日用量汇总（永久保留）；作息来自最近保留期内的逐分钟记录。",
  "活跃用户只统计当年有用量记录的平台账号，不含管理员。",
  "寄语最多 200 字，会显示在每位用户的回顾里。",
];
const PREVIEW_RULES = [
  "按所选年份实时计算并打开预览页，不会改动设置。",
  "用户不存在时提示账号不存在；没有用量的账号也能预览。",
];

const router = useRouter();
const data = ref<AdminAnnualReviewSettingsResp | null>(null);
const loading = ref(false);
const error = ref("");
const savingEnabled = ref(false);
const savingYear = ref(false);
const savingGreeting = ref(false);
const draftGreeting = ref("");
const previewUsername = ref("");
const previewYear = ref(new Date().getFullYear());
const usersLoading = ref(false);
const userList = ref<PointsUser[]>([]);

const previewUserOptions = computed(() =>
  userList.value.map((u) => {
    const parts = [u.username];
    if (u.real_name) parts.push(u.real_name);
    if (u.student_id) parts.push(u.student_id);
    return { username: u.username, label: parts.join(" · ") };
  }),
);

const yearOptions = computed(() => data.value?.years ?? []);
const greetingDirty = computed(() => (data.value?.greeting ?? "") !== draftGreeting.value);

function client() {
  return new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
}

function errorText(e: any): string {
  return e?.message ?? String(e);
}

let requestSeq = 0;
async function load(): Promise<void> {
  const seq = ++requestSeq;
  loading.value = true;
  try {
    const resp = await client().getAdminAnnualReviewSettings();
    if (seq !== requestSeq) return;
    data.value = resp;
    draftGreeting.value = resp.greeting;
    if (!yearOptions.value.some((item) => item.year === previewYear.value)) previewYear.value = resp.year;
    error.value = "";
  } catch (e) {
    if (seq === requestSeq) error.value = errorText(e);
  } finally {
    if (seq === requestSeq) loading.value = false;
  }
}

async function applyPatch(patch: { enabled?: boolean; year?: number; greeting?: string }): Promise<void> {
  const resp = await client().updateAdminAnnualReviewSettings(patch);
  data.value = resp;
  draftGreeting.value = resp.greeting;
  if (!yearOptions.value.some((item) => item.year === previewYear.value)) previewYear.value = resp.year;
  error.value = "";
}

async function setEnabled(on: boolean) {
  savingEnabled.value = true;
  try {
    await applyPatch({ enabled: on });
  } catch (e) {
    ElMessage.error(errorText(e));
  } finally {
    savingEnabled.value = false;
  }
}

async function setYear(year: number) {
  if (!data.value || data.value.year === year) return;
  savingYear.value = true;
  try {
    await applyPatch({ year });
    previewYear.value = year;
  } catch (e) {
    ElMessage.error(errorText(e));
  } finally {
    savingYear.value = false;
  }
}

async function saveGreeting() {
  savingGreeting.value = true;
  try {
    await applyPatch({ greeting: draftGreeting.value });
    ElMessage.success("寄语已保存");
  } catch (e) {
    ElMessage.error(errorText(e));
  } finally {
    savingGreeting.value = false;
  }
}

function openPreview() {
  const query: Record<string, string> = { preview: "1", year: String(previewYear.value) };
  const username = previewUsername.value.trim();
  if (username) query.preview_user = username;
  const href = router.resolve({ path: "/user/annual-review", query }).href;
  window.open(href, "_blank", "noopener");
}

async function loadUsers(): Promise<void> {
  if (userList.value.length > 0 || usersLoading.value) return;
  usersLoading.value = true;
  try {
    const resp = await client().adminPointsUsers({ limit: 1000 });
    userList.value = resp.users ?? [];
  } catch {
    // 加载失败时仍可手动输入用户名预览
  } finally {
    usersLoading.value = false;
  }
}

onMounted(() => {
  void load();
  void loadUsers();
});

defineExpose({ load, loading });
</script>

<style scoped>
.annual-review-panel { display: flex; flex-direction: column; gap: 14px; min-width: 0; }
.mode-card :deep(.el-card__body) { padding: 16px 18px; }
.mode-row { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 12px; }
.mode-name { display: inline-flex; align-items: center; color: #0f172a; font-size: 15px; font-weight: 700; }
.mode-hint { color: #64748b; font-size: 13px; }
.card-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
.card-title { display: inline-flex; align-items: center; color: #0f172a; font-size: 14px; font-weight: 700; }
.form-grid { display: flex; flex-direction: column; gap: 16px; }
.form-row { display: flex; align-items: center; flex-wrap: wrap; gap: 10px 14px; }
.form-row-top { align-items: flex-start; }
.form-label { width: 72px; flex: 0 0 auto; color: #334155; font-size: 13px; font-weight: 650; }
.year-stats { color: #334155; font-size: 13px; }
.muted { color: #64748b; font-size: 12.5px; }
.greeting-editor { flex: 1; min-width: 240px; display: flex; flex-direction: column; gap: 8px; }
.greeting-actions { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.preview-row { display: flex; align-items: center; flex-wrap: wrap; gap: 10px; }
@media (max-width: 640px) {
  .form-label { width: auto; }
  .greeting-editor { min-width: 0; width: 100%; }
  .preview-row :deep(.el-input),
  .preview-row :deep(.el-select) { width: 100% !important; }
}
</style>
