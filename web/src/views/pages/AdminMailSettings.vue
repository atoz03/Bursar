<template>
  <div class="mail-page">
    <section class="ops-page-hero">
      <div class="ops-hero-copy">
        <div class="ops-title-row">
          <span class="ops-hero-icon"><el-icon><Message /></el-icon></span>
          <h1>邮件设置</h1>
        </div>
      </div>
      <GlassTabs v-model="activeTab" class="ops-hero-tabs" :items="TABS" aria-label="邮件设置工作区" />
    </section>

    <el-alert v-if="error" :title="error" type="error" show-icon closable @close="error = ''" />

    <template v-if="activeTab === 'servers'">
      <el-form v-if="savedForm" label-position="top" class="compact-form mail-grid" @submit.prevent="save">
        <el-card class="mail-card">
          <template #header>
            <div class="card-head">
              <strong><el-icon><Promotion /></el-icon>主 SMTP</strong>
              <el-tag round size="small" effect="light" :type="passwordSet ? 'success' : 'warning'">{{ passwordSet ? "密码已保存" : "未配置" }}</el-tag>
            </div>
          </template>
          <div class="field-grid">
            <el-form-item label="主机" required><el-input v-model="form.smtp_host" placeholder="smtp.example.org" /></el-form-item>
            <el-form-item label="端口" required><el-input-number v-model="form.smtp_port" :min="1" :max="65535" :controls="false" placeholder="587" /></el-form-item>
            <el-form-item label="用户名" required><el-input v-model="form.smtp_user" autocomplete="off" placeholder="mailer@example.org" /></el-form-item>
            <el-form-item label="密码"><el-input v-model="smtpPass" type="password" show-password autocomplete="new-password" :placeholder="passwordSet ? '留空表示不修改' : ''" /></el-form-item>
            <el-form-item label="发件邮箱" required><el-input v-model="form.from_email" placeholder="建议与 SMTP 用户名一致" /></el-form-item>
            <el-form-item label="发件人名称"><el-input v-model="form.from_name" :placeholder="authState.platformName" /></el-form-item>
          </div>
        </el-card>

        <el-card class="mail-card">
          <template #header>
            <div class="card-head">
              <strong><el-icon><Connection /></el-icon>副 SMTP<InfoTip :items="BACKUP_RULES" :width="340" /></strong>
              <el-radio-group v-if="form.backup_smtp_enabled" v-model="form.backup_smtp_mode" size="small" aria-label="使用方式">
                <el-radio-button value="fallback">故障切换</el-radio-button>
                <el-radio-button value="notifications_first">通知分流</el-radio-button>
              </el-radio-group>
              <el-tag round size="small" effect="light" :type="backupPasswordSet ? 'success' : 'info'">{{ backupPasswordSet ? "密码已保存" : "未配置" }}</el-tag>
              <el-switch v-model="form.backup_smtp_enabled" aria-label="启用副 SMTP" />
            </div>
          </template>
          <div class="field-grid">
            <el-form-item label="主机" :required="form.backup_smtp_enabled"><el-input v-model="form.backup_smtp_host" placeholder="smtp.example.com" /></el-form-item>
            <el-form-item label="端口" :required="form.backup_smtp_enabled"><el-input-number v-model="form.backup_smtp_port" :min="1" :max="65535" :controls="false" placeholder="587" /></el-form-item>
            <el-form-item label="用户名" :required="form.backup_smtp_enabled"><el-input v-model="form.backup_smtp_user" autocomplete="off" placeholder="xxx@example.com" /></el-form-item>
            <el-form-item label="密码"><el-input v-model="backupPass" type="password" show-password autocomplete="new-password" :placeholder="backupPasswordSet ? '留空表示不修改' : ''" /></el-form-item>
            <el-form-item label="发件邮箱"><el-input v-model="form.backup_from_email" placeholder="留空则使用副 SMTP 用户名" /></el-form-item>
            <el-form-item label="发件人名称"><el-input v-model="form.backup_from_name" placeholder="留空则与主 SMTP 相同" /></el-form-item>
          </div>
        </el-card>

        <el-card class="action-bar">
          <div class="bar-group">
            <span class="bar-label">积分预警邮件阈值<InfoTip :items="THRESHOLD_RULES" :width="320" /></span>
            <el-input-number v-model="form.points_warning_email_threshold" size="small" :min="0" :step="10" :precision="2" aria-label="积分预警邮件阈值" />
            <el-button type="primary" native-type="submit" :loading="saving" :disabled="!changed">保存设置</el-button>
          </div>
          <div class="bar-test">
            <div class="bar-group">
              <el-select
                v-model="testUsername"
                filterable
                clearable
                remote
                :remote-method="searchUsers"
                :loading="usersLoading"
                placeholder="测试收件人"
                aria-label="测试收件人"
                @visible-change="searchUsers('')"
              >
                <el-option v-for="u in userOptions" :key="u.username" :label="userLabel(u)" :value="u.username">
                  <span class="user-option" translate="no"><span>{{ userLabel(u) }}</span><small>{{ u.email }}</small></span>
                </el-option>
              </el-select>
              <el-radio-group v-model="testChannel" aria-label="发信器">
                <el-radio-button value="primary">主 SMTP</el-radio-button>
                <el-radio-button value="backup">副 SMTP</el-radio-button>
              </el-radio-group>
              <el-button :loading="testing" :disabled="!testUser" @click="sendTest">发送测试</el-button>
              <InfoTip :content="TEST_RULE" />
            </div>
            <div v-if="testUser" class="test-target">
              <span translate="no">{{ testUser.email }}</span>
              <span v-if="testUser.student_id">{{ `学号 ${testUser.student_id}` }}</span>
            </div>
          </div>
        </el-card>
      </el-form>
    </template>

    <div v-else class="mail-grid">
      <el-card class="mail-card">
        <template #header>
          <div class="card-head"><strong><el-icon><EditPen /></el-icon>邮件内容</strong></div>
        </template>
        <el-form label-position="top" class="compact-form bulk-form" @submit.prevent>
          <el-form-item>
            <template #label>收件人<InfoTip :content="RECIPIENT_RULE" /></template>
            <el-radio-group v-model="mailAllUsers" aria-label="收件人">
              <el-radio-button :value="false">指定用户</el-radio-button>
              <el-radio-button :value="true">全部普通用户</el-radio-button>
            </el-radio-group>
            <el-select
              v-if="!mailAllUsers"
              v-model="mailUsernames"
              multiple
              filterable
              clearable
              remote
              :remote-method="searchUsers"
              :loading="usersLoading"
              placeholder="输入账号、姓名、学号或邮箱"
              aria-label="指定用户"
              @visible-change="searchUsers('')"
            >
              <el-option v-for="u in userOptions" :key="u.username" :label="userLabel(u)" :value="u.username">
                <span class="user-option" translate="no"><span>{{ userLabel(u) }}</span><small>{{ u.email }}</small></span>
              </el-option>
            </el-select>
          </el-form-item>
          <el-form-item label="邮件主题">
            <el-input v-model="mailSubject" placeholder="例如：平台维护通知" />
          </el-form-item>
          <el-form-item>
            <template #label>邮件正文<InfoTip :items="BODY_RULES" /></template>
            <el-input v-model="mailBody" type="textarea" :autosize="{ minRows: 10 }" resize="none" aria-label="邮件正文" />
          </el-form-item>
        </el-form>
        <div class="bulk-foot">
          <span>{{ `收件人 ${recipientCount} 人` }}</span>
          <el-button type="primary" :loading="sendingBulk" :disabled="!canSendBulk" @click="sendBulkMail">
            <el-icon v-if="!sendingBulk"><Promotion /></el-icon>
            <span>发送邮件</span>
          </el-button>
        </div>
      </el-card>

      <el-card class="mail-card">
        <template #header>
          <div class="card-head"><strong><el-icon><View /></el-icon>预览</strong></div>
        </template>
        <dl class="mail-meta">
          <dt>发件人</dt>
          <dd translate="no">{{ sender }}</dd>
          <dt>收件人</dt>
          <dd translate="no">{{ previewUser?.email || "-" }}</dd>
          <dt>主题</dt>
          <dd class="mail-subject" translate="no">{{ mailSubject.trim() || "-" }}</dd>
        </dl>
        <div class="mail-body" translate="no">{{ previewBody }}</div>
      </el-card>

      <el-card v-if="bulkResult" class="mail-card result-card" :class="{ 'is-clean': !bulkResult.failures.length }">
        <template #header>
          <div class="card-head">
            <strong><el-icon><Finished /></el-icon>发送结果</strong>
            <el-tag round size="small" effect="light" type="success">{{ `成功 ${bulkResult.success}` }}</el-tag>
            <el-tag v-if="bulkResult.failures.length" round size="small" effect="light" type="danger">{{ `失败 ${bulkResult.failures.length}` }}</el-tag>
            <span class="result-facts"><span translate="no">{{ bulkResult.subject }}</span><span>{{ bulkResult.finishedAt }}</span></span>
          </div>
        </template>
        <template v-if="bulkResult.failures.length">
          <el-table v-if="!isMobile" :data="failuresPager.rows" row-key="username">
            <el-table-column label="平台账号" min-width="150">
              <template #default="{ row }"><strong translate="no">{{ row.username }}</strong></template>
            </el-table-column>
            <el-table-column label="邮箱" min-width="220">
              <template #default="{ row }"><span translate="no">{{ row.email || "-" }}</span></template>
            </el-table-column>
            <el-table-column label="原因" min-width="400">
              <template #default="{ row }"><span class="failure-reason">{{ row.error }}</span></template>
            </el-table-column>
          </el-table>
          <div v-else class="mobile-card-list">
            <div v-for="row in failuresPager.rows" :key="row.username" class="mobile-item-card">
              <strong translate="no">{{ row.username }}</strong>
              <div class="mobile-item-sub" translate="no">{{ row.email || "-" }}</div>
              <div class="mobile-item-sub failure-reason">{{ row.error }}</div>
            </div>
          </div>
          <TablePager :pager="failuresPager" />
        </template>
      </el-card>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, reactive, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { ElMessage, ElMessageBox } from "element-plus";
import { Connection, EditPen, Finished, Message, Promotion, View } from "@element-plus/icons-vue";
import { ApiClient, type AdminUserDetail, type BackupSmtpMode, type MailTestChannel } from "../../lib/api";
import { settingsState } from "../../lib/settingsStore";
import { authState } from "../../lib/authStore";
import { deviceState } from "../../lib/device";
import { useClientPager } from "../../lib/pager";
import { formatServerDateTime } from "../../lib/time";
import GlassTabs, { type GlassTabItem } from "../../components/GlassTabs.vue";
import InfoTip from "../../components/InfoTip.vue";
import TablePager from "../../components/TablePager.vue";

type MailTab = "servers" | "bulk";
type BulkFailure = { username: string; email: string; error: string };

const TABS: GlassTabItem<MailTab>[] = [
  { key: "servers", label: "发信服务器配置" },
  { key: "bulk", label: "群发通知邮件" },
];
const BACKUP_RULES = [
  "故障切换：所有邮件先走主 SMTP，失败时改用副 SMTP。",
  "通知分流：通知邮件先走副 SMTP，失败时改用主 SMTP；其余邮件仍先走主 SMTP。",
  "通知邮件指邮件兜底的个人消息，以及发往常用通知邮箱的验证码、测试邮件与积分余额预警。",
];
const THRESHOLD_RULES = [
  "余额从阈值以上降到该值（含）以下时发送一次；填 0 关闭。",
  "余额按通用积分、结转积分与充值积分之和计算，不含节点专属积分。",
];
const TEST_RULE = "使用已保存的设置，只测试所选的一台，失败时不会改用另一台。";
const RECIPIENT_RULE = "发到注册邮箱，不含管理员、高级用户与没有邮箱的账号。";
const BODY_RULES = ["{{username}} 替换为平台账号，{{real_name}} 替换为真实姓名。", "以纯文本发送。"];

const route = useRoute();
const router = useRouter();
const isMobile = computed(() => deviceState.isMobile);
const activeTab = ref<MailTab>(tabFromQuery(route.query.tab));

const error = ref("");
const saving = ref(false);
const testing = ref(false);
const sendingBulk = ref(false);
const usersLoading = ref(false);

const form = reactive({
  smtp_host: "",
  smtp_port: 587,
  smtp_user: "",
  from_email: "",
  from_name: "",
  points_warning_email_threshold: 100,
  backup_smtp_enabled: false,
  backup_smtp_mode: "fallback" as BackupSmtpMode,
  backup_smtp_host: "",
  backup_smtp_port: 587,
  backup_smtp_user: "",
  backup_from_email: "",
  backup_from_name: "",
});
const smtpPass = ref("");
const backupPass = ref("");
const passwordSet = ref(false);
const backupPasswordSet = ref(false);
// The form as last read from the server; null until then, so an unread form cannot be saved over the settings.
const savedForm = ref<typeof form | null>(null);
const changed = computed(() => !!smtpPass.value || !!backupPass.value || JSON.stringify(form) !== JSON.stringify(savedForm.value));

const mailUsers = ref<AdminUserDetail[]>([]);
const userKeyword = ref("");
const userOptions = computed(() => {
  const keyword = userKeyword.value.trim().toLowerCase();
  const matches = (u: AdminUserDetail) => [u.username, u.real_name, u.email, u.student_id].some((text) => (text ?? "").toLowerCase().includes(keyword));
  return mailUsers.value.filter(matches).slice(0, 100);
});

const testUsername = ref("");
const testChannel = ref<MailTestChannel>("primary");
const testUser = computed(() => mailUsers.value.find((u) => u.username === testUsername.value) ?? null);

const mailAllUsers = ref(false);
const mailUsernames = ref<string[]>([]);
const mailSubject = ref(`${authState.platformName} 平台通知`);
const mailBody = ref(`你好 {{real_name}}（{{username}}）：\n\n这里是平台通知内容。\n\n${authState.platformName} 团队`);
const recipientCount = computed(() => (mailAllUsers.value ? mailUsers.value.length : mailUsernames.value.length));
const canSendBulk = computed(() => recipientCount.value > 0 && !!mailSubject.value.trim() && !!mailBody.value.trim());
const bulkResult = ref<{ subject: string; finishedAt: string; success: number; failures: BulkFailure[] } | null>(null);
const failuresPager = useClientPager(() => bulkResult.value?.failures);

const sender = computed(() => (savedForm.value ? `${savedForm.value.from_name} <${savedForm.value.from_email}>` : "-"));
const previewUser = computed(() => mailUsers.value.find((u) => mailAllUsers.value || u.username === mailUsernames.value[0]) ?? null);
const previewBody = computed(() => {
  const user = previewUser.value;
  const body = mailBody.value.trim();
  return user ? body.replaceAll("{{username}}", user.username).replaceAll("{{real_name}}", user.real_name ?? "") : body;
});

function tabFromQuery(value: unknown): MailTab {
  return value === "bulk" ? "bulk" : "servers";
}

function apiClient(): ApiClient {
  return new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
}

function userLabel(u: AdminUserDetail): string {
  return u.real_name ? `${u.username}（${u.real_name}）` : u.username;
}

function searchUsers(query: string): void {
  userKeyword.value = query;
}

async function loadSettings(): Promise<void> {
  const mail = await apiClient().adminGetMailSettings();
  Object.assign(form, {
    smtp_host: mail.smtp_host || "",
    smtp_port: mail.smtp_port || 587,
    smtp_user: mail.smtp_user ?? "",
    from_email: mail.from_email || mail.smtp_user || "",
    from_name: mail.from_name || authState.platformName,
    points_warning_email_threshold: Number(mail.points_warning_email_threshold ?? 100),
    backup_smtp_enabled: !!mail.backup_smtp_enabled,
    backup_smtp_mode: mail.backup_smtp_mode || "fallback",
    backup_smtp_host: mail.backup_smtp_host ?? "",
    backup_smtp_port: mail.backup_smtp_port || 587,
    backup_smtp_user: mail.backup_smtp_user ?? "",
    backup_from_email: mail.backup_from_email ?? "",
    backup_from_name: mail.backup_from_name ?? "",
  });
  smtpPass.value = "";
  backupPass.value = "";
  passwordSet.value = !!mail.smtp_password_set;
  backupPasswordSet.value = !!mail.backup_smtp_pass_set;
  savedForm.value = { ...form };
}

async function loadUsers(): Promise<void> {
  usersLoading.value = true;
  try {
    const { users } = await apiClient().adminUsersDetails(2000);
    mailUsers.value = (users ?? []).filter((u) => u.role === "user" && !!u.email?.trim());
  } finally {
    usersLoading.value = false;
  }
}

function formProblem(): string {
  if (!form.smtp_host.trim()) return "请填写 SMTP 主机";
  if (!form.smtp_user.trim()) return "请填写 SMTP 用户名";
  if (!form.from_email.trim()) return "请填写发件邮箱";
  if (smtpPass.value && !smtpPass.value.trim()) return "SMTP 密码不能为空";
  if (form.backup_smtp_enabled && !form.backup_smtp_host.trim()) return "请填写副 SMTP 主机";
  if (form.backup_smtp_enabled && !form.backup_smtp_user.trim()) return "请填写副 SMTP 用户名";
  if (backupPass.value && !backupPass.value.trim()) return "副 SMTP 密码不能为空";
  return "";
}

async function save(): Promise<void> {
  const problem = formProblem();
  if (problem) {
    ElMessage.warning(problem);
    return;
  }
  error.value = "";
  saving.value = true;
  try {
    await apiClient().adminSetMailSettings({
      ...form,
      smtp_port: form.smtp_port || 587,
      smtp_pass: smtpPass.value,
      update_pass: !!smtpPass.value,
      points_warning_email_threshold: Number(form.points_warning_email_threshold || 0),
      backup_smtp_port: form.backup_smtp_port || 587,
      backup_smtp_pass: backupPass.value,
      update_backup_pass: !!backupPass.value,
    });
    ElMessage.success("保存成功");
    await loadSettings();
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    saving.value = false;
  }
}

async function sendTest(): Promise<void> {
  if (!testUser.value) return;
  const { username, email } = testUser.value;
  error.value = "";
  testing.value = true;
  try {
    const sent = await apiClient().adminMailTest(username, testChannel.value);
    ElMessage.success({ message: `${sent.channel === "backup" ? "副 SMTP" : "主 SMTP"} 已发送测试邮件到 ${sent.email}`, duration: 6000 });
  } catch (e: any) {
    const message = String(e?.message ?? e).trim();
    if (e?.status === 404 && message === "请求的资源不存在") {
      const base = settingsState.baseUrl.trim() || window.location.origin;
      error.value = `测试邮件接口不可用：当前控制器地址为 ${base}，请确认该实例已更新并重启。`;
    } else {
      error.value = `发送失败（目标邮箱：${email}）：${message || "未知错误"}`;
    }
  } finally {
    testing.value = false;
  }
}

async function sendBulkMail(): Promise<void> {
  const subject = mailSubject.value.trim();
  try {
    await ElMessageBox.confirm(`向 ${recipientCount.value} 位用户发送「${subject}」？`, "群发通知邮件", {
      confirmButtonText: "发送",
      cancelButtonText: "取消",
      type: "warning",
    });
  } catch {
    return;
  }
  error.value = "";
  sendingBulk.value = true;
  try {
    const sent = await apiClient().adminMailSend({
      all_users: mailAllUsers.value,
      usernames: mailAllUsers.value ? [] : mailUsernames.value,
      subject,
      body: mailBody.value.trim(),
    });
    bulkResult.value = {
      subject,
      finishedAt: formatServerDateTime(Date.now()),
      success: sent.success,
      failures: sent.results.filter((r) => !r.success).map((r) => ({ username: r.username, email: r.email, error: r.error || "未知错误" })),
    };
    failuresPager.reset();
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    sendingBulk.value = false;
  }
}

watch(activeTab, (tab) => {
  if (tabFromQuery(route.query.tab) === tab) return;
  const query = { ...route.query };
  if (tab === "servers") delete query.tab;
  else query.tab = tab;
  void router.replace({ query });
});
watch(() => route.query.tab, (value) => {
  activeTab.value = tabFromQuery(value);
});

for (const load of [loadSettings, loadUsers]) {
  load().catch((e: any) => {
    error.value = e?.message ?? String(e);
  });
}
</script>

<style scoped src="./notifications/compactForm.css"></style>
<style scoped>
.mail-page { display: flex; flex-direction: column; gap: 16px; min-width: 0; }
.mail-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; }
.mail-card { display: flex; flex-direction: column; }
.mail-card :deep(.el-card__header) { padding: 12px 18px; }
.mail-card :deep(.el-card__body) { display: flex; flex: 1 1 auto; flex-direction: column; padding: 14px 18px 18px; }

.card-head { display: flex; align-items: center; gap: 8px 10px; flex-wrap: wrap; min-height: 24px; }
.card-head :deep(.el-radio-button__inner) { padding-inline: 9px; }
.card-head > strong { display: inline-flex; align-items: center; margin-right: auto; font-size: 15px; }
.card-head > strong > .el-icon { margin-right: 8px; color: #3b82f6; font-size: 16px; }
.card-head .el-switch { height: 24px; }

.action-bar { grid-column: 1 / -1; overflow-x: clip; }
/* Each part draws a divider on its left; that of the first part in a row falls outside the card, which cuts it off. */
.action-bar :deep(.el-card__body) { display: flex; align-items: flex-start; gap: 12px 0; flex-wrap: wrap; margin-left: -27px; padding: 13px 18px; }
.action-bar > :deep(.el-card__body) > * { padding-left: 26px; border-left: 1px solid rgba(203, 213, 225, .6); }
.action-bar > :deep(.el-card__body) > .bar-group { padding-right: 26px; }
.bar-group { display: flex; align-items: center; gap: 8px 12px; flex-wrap: wrap; min-height: 36px; }
.bar-label { display: inline-flex; align-items: center; color: #334155; font-weight: 600; }
.bar-group .el-input-number { width: 148px; min-width: 0; }
.bar-test { flex: 1 1 466px; min-width: 0; }
.bar-test .el-select { flex: 1 1 130px; min-width: 0; }
.bar-test :deep(.info-tip-trigger) { margin-left: -4px; }
.test-target { display: flex; gap: 2px 14px; flex-wrap: wrap; padding: 2px 0 2px 12px; color: #64748b; font-size: 12.5px; font-variant-numeric: tabular-nums; }
.user-option { display: flex; align-items: center; justify-content: space-between; gap: 20px; }
.user-option small { color: #94a3b8; font-size: 12px; }
/* The theme paints disabled primary buttons like enabled ones. */
.mail-page .el-button--primary.is-disabled { opacity: .5; }

.bulk-form { display: flex; flex-direction: column; gap: 14px; }
.bulk-form .el-select { width: 100%; margin-top: 8px; }
.bulk-form :deep(.el-textarea__inner) { padding: 10px 12px; font-size: 13.5px; line-height: 1.65; }
.bulk-foot { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-top: auto; padding-top: 14px; color: #64748b; font-size: 12.5px; font-variant-numeric: tabular-nums; }
.mail-meta { display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 7px 14px; margin: 0; padding-bottom: 14px; border-bottom: 1px solid rgba(203, 213, 225, .6); font-size: 13px; line-height: 1.5; }
.mail-meta dt { color: #94a3b8; }
.mail-meta dd { margin: 0; color: #334155; overflow-wrap: anywhere; }
.mail-meta .mail-subject { color: #0f172a; font-weight: 650; }
.mail-body { padding-top: 14px; color: #334155; font-size: 14px; line-height: 1.7; overflow-wrap: anywhere; white-space: pre-wrap; }

.result-card { grid-column: 1 / -1; }
.result-card .card-head > strong { margin-right: 4px; }
.result-card.is-clean :deep(.el-card__header) { border-bottom: 0; }
.result-card.is-clean :deep(.el-card__body) { display: none; }
.result-facts { display: inline-flex; gap: 4px 14px; flex-wrap: wrap; margin-left: auto; color: #94a3b8; font-size: 12.5px; font-variant-numeric: tabular-nums; }
.failure-reason { color: #b91c1c; font-size: 12.5px; overflow-wrap: anywhere; }

html.is-mobile-ui .mail-page,
html.is-mobile-ui .mail-grid { gap: 12px; }
html.is-mobile-ui .mail-grid { grid-template-columns: minmax(0, 1fr); }
html.is-mobile-ui .card-head .el-radio-group { order: 1; flex: 0 0 100%; }
html.is-mobile-ui .action-bar > :deep(.el-card__body) { margin-left: 0; }
html.is-mobile-ui .action-bar > :deep(.el-card__body) > * { width: 100%; padding-inline: 0; border-left: 0; }
html.is-mobile-ui .bar-label { flex: 0 0 100%; }
html.is-mobile-ui .bar-group .el-input-number { flex: 1 1 0; width: auto !important; }
html.is-mobile-ui .bar-test { display: flex; align-items: center; gap: 8px 12px; flex-wrap: wrap; padding-top: 12px; border-top: 1px solid #e2e8f0; }
html.is-mobile-ui .bar-test .bar-group { display: contents; }
html.is-mobile-ui .bar-test .el-select { order: -2; flex-basis: 100%; }
html.is-mobile-ui .test-target { order: -1; flex: 0 0 100%; padding-top: 0; }
</style>
