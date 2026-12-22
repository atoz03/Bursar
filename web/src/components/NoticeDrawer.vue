<template>
  <el-drawer
    :model-value="modelValue"
    :size="isMobile ? '94%' : '560px'"
    direction="rtl"
    append-to-body
    class="notice-drawer"
    @update:model-value="emit('update:modelValue', $event)"
  >
    <template #header="{ titleId, titleClass }">
      <span :id="titleId" class="notice-title" :class="titleClass">{{ drawerTitle }}</span>
      <GlassTabs v-model="activeTab" class="notice-tabs" :items="tabs" :aria-label="drawerTitle" />
      <button type="button" class="notice-refresh" :disabled="loading" :title="t('刷新', 'Refresh')" :aria-label="t('刷新', 'Refresh')" @click="reload">
        <el-icon :class="{ 'is-loading': loading }"><Refresh /></el-icon>
      </button>
    </template>

    <el-alert v-if="error" :title="error" type="error" show-icon :closable="false" class="notice-error" />

    <div v-if="activeTab === 'inbox'" v-loading="loading && !inboxState.items.length" class="notice-list">
      <div class="inbox-bar">
        <el-button v-if="inboxState.unreadCount && inboxState.items.length" link type="primary" :loading="markingAll" @click="markAllRead">
          {{ t("全部已读", "Mark All as Read") }}
        </el-button>
        <el-button link class="inbox-settings" @click="goTo('/user/notifications')">
          <el-icon><Setting /></el-icon>
          <span>{{ t("通知设置", "Notification Settings") }}</span>
        </el-button>
      </div>
      <div v-if="!loading && !inboxState.items.length" class="notice-empty">{{ t("暂无个人消息", "No messages yet") }}</div>
      <article
        v-for="n in inboxState.items"
        :key="n.id"
        class="notice-item is-message"
        :class="[`is-${n.priority}`, { 'is-unread': !n.read_at }]"
      >
        <div class="notice-head">
          <strong>{{ n.title }}</strong>
          <span v-if="!n.read_at" class="unread-dot" role="img" :aria-label="t('未读', 'Unread')" />
        </div>
        <div class="notice-meta">
          <el-tag round size="small" :type="priorityTagType(n.priority)" effect="light">{{ priorityShortLabel(n.priority) }}</el-tag>
          <time>{{ formatServerMinute(n.created_at) }}</time>
          <span class="notice-actions">
            <el-button v-if="n.link_path" link type="primary" @click="openMessage(n)">{{ t("查看", "View") }}</el-button>
            <el-button v-if="!n.read_at" link :loading="markingId === n.id" @click="markRead(n)">{{ t("标为已读", "Mark as Read") }}</el-button>
          </span>
        </div>
        <!-- One element per line, so that the English mode can look up each line. -->
        <div v-if="n.body" class="notice-text">
          <div v-for="(line, i) in n.body.split('\n')" :key="i">{{ line }}</div>
        </div>
      </article>
      <el-button v-if="inboxState.hasMore" class="inbox-more" :loading="loadingMore" @click="loadMore">{{ t("加载更多", "Load More") }}</el-button>
    </div>

    <div v-else-if="activeTab === 'announcements'" v-loading="loading && !announcements.length" class="notice-list">
      <div v-if="!loading && !announcements.length" class="notice-empty">{{ t("暂无公告", "No announcements yet") }}</div>
      <article v-for="a in announcements" :key="a.announcement_id" class="notice-item" :class="{ 'is-pinned': a.pinned }">
        <div class="notice-head"><strong>{{ a.title }}</strong></div>
        <div class="notice-meta">
          <el-tag v-if="a.pinned" round size="small" type="primary" effect="light">{{ t("置顶", "Pinned") }}</el-tag>
          <time>{{ formatServerMinute(a.created_at) }}</time>
        </div>
        <div class="md-body" v-html="renderMarkdown(a.content)" />
        <AnnouncementFile v-if="a.attachment_filename" class="notice-file" :announcement="a" />
      </article>
    </div>

    <div v-else v-loading="loading && !guidelineContent" class="notice-list">
      <div class="md-body" v-html="renderMarkdown(guidelineContent)" />
    </div>
  </el-drawer>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { ElMessage } from "element-plus";
import { Refresh, Setting } from "@element-plus/icons-vue";
import { ApiClient, type Announcement, type UserNotification } from "../lib/api";
import { settingsState } from "../lib/settingsStore";
import { authState } from "../lib/authStore";
import { renderMarkdown } from "../lib/markdown";
import { formatServerMinute, toServerEpochMs } from "../lib/time";
import { deviceState } from "../lib/device";
import { hasPersonalInbox, inboxState, loadInboxItems, loadMoreInboxItems, markInboxRead, type NoticeDrawerTab } from "../lib/inboxStore";
import { priorityShortLabel, priorityTagType } from "../lib/notificationPriority";
import { pickText } from "../lib/uiLocale";
import AnnouncementFile from "./AnnouncementFile.vue";
import GlassTabs, { type GlassTabItem } from "./GlassTabs.vue";

const props = withDefaults(
  defineProps<{
    modelValue: boolean;
    initialTab?: NoticeDrawerTab;
    unreadAnnouncements?: number;
  }>(),
  {
    initialTab: "announcements",
    unreadAnnouncements: 0,
  },
);

const emit = defineEmits<{
  (e: "update:modelValue", value: boolean): void;
}>();

const route = useRoute();
const router = useRouter();
const isMobile = computed(() => deviceState.isMobile);
const activeTab = ref<NoticeDrawerTab>(props.initialTab);
const loading = ref(false);
const loadingMore = ref(false);
const markingAll = ref(false);
const markingId = ref(0);
const error = ref("");
const guidelineContent = ref("");
const announcements = ref<Announcement[]>([]);
let reportedAnnouncementId = 0;

const drawerTitle = computed(() => (hasPersonalInbox.value ? t("消息与公告", "Messages & Notices") : t("公告与用户准则", "Notices & Guidelines")));
const tabs = computed<GlassTabItem<NoticeDrawerTab>[]>(() => [
  ...(hasPersonalInbox.value ? [unreadTab("inbox", t("个人消息", "Messages"), inboxState.unreadCount)] : []),
  unreadTab("announcements", t("公告通知", "Announcements"), props.unreadAnnouncements),
  { key: "guideline", label: t("用户准则", "Guidelines") },
]);

function unreadTab(key: NoticeDrawerTab, label: string, unread: number): GlassTabItem<NoticeDrawerTab> {
  return { key, label, count: unread || null };
}

function t(zh: string, en: string): string {
  return pickText(zh, en);
}

function noticeSeenKey(): string {
  const u = String(authState.username || "").trim() || "anonymous";
  return `gpuops_seen_announcement_ts_${u}`;
}

async function markAnnouncementSeen(rows: Announcement[]) {
  if (!rows.length) return;
  const maxId = rows.reduce((acc, x) => Math.max(acc, Number(x.announcement_id || 0)), 0);
  if (maxId > 0 && maxId === reportedAnnouncementId) return;
  const latest = rows
    .map((x) => String(x.created_at || "").trim())
    .filter(Boolean)
    .sort((a, b) => toServerEpochMs(a) - toServerEpochMs(b))
    .at(-1);
  if (latest) {
    try {
      localStorage.setItem(noticeSeenKey(), latest);
    } catch {
      // ignore
    }
  }
  if (maxId > 0 && authState.authenticated) {
    try {
      const client = new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
      await client.markAnnouncementSeen(maxId);
      reportedAnnouncementId = maxId;
    } catch {
      // ignore fallback
    }
  }
  if (maxId > 0 || latest) {
    window.dispatchEvent(new CustomEvent("gpuops-announcement-seen", { detail: { latest, announcementId: maxId } }));
  }
}

async function reload() {
  loading.value = true;
  error.value = "";
  try {
    const client = new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
    const [gRes, aRes, iRes] = await Promise.allSettled([
      client.guideline(),
      client.announcements(100),
      hasPersonalInbox.value ? loadInboxItems() : Promise.resolve(),
    ]);
    const errs: string[] = [];
    if (gRes.status === "fulfilled") {
      guidelineContent.value = String(gRes.value.content || "").trim() || t("暂无用户准则，请联系管理员。", "No user guidelines configured yet.");
    } else {
      errs.push(gRes.reason?.message ?? String(gRes.reason));
    }
    if (aRes.status === "fulfilled") {
      announcements.value = aRes.value.announcements ?? [];
    } else {
      errs.push(aRes.reason?.message ?? String(aRes.reason));
    }
    if (iRes.status === "rejected") errs.push(iRes.reason?.message ?? String(iRes.reason));
    if (errs.length > 0) {
      error.value = errs.join("；");
    }
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    loading.value = false;
  }
}

async function loadMore() {
  loadingMore.value = true;
  try {
    await loadMoreInboxItems();
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    loadingMore.value = false;
  }
}

async function markRead(n: UserNotification) {
  markingId.value = n.id;
  try {
    await markInboxRead({ ids: [n.id] });
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    markingId.value = 0;
  }
}

// Leaves messages that arrived after the list was loaded unread.
async function markAllRead() {
  markingAll.value = true;
  try {
    await markInboxRead({ all: true, up_to_id: Math.max(...inboxState.items.map((n) => n.id)) });
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    markingAll.value = false;
  }
}

function openMessage(n: UserNotification) {
  if (!n.read_at) void markRead(n);
  goTo(n.link_path);
}

function goTo(path: string) {
  emit("update:modelValue", false);
  if (route.fullPath !== path) void router.push(path);
}

watch(
  () => props.initialTab,
  (tab) => {
    activeTab.value = tab;
  },
);

watch(
  () => props.modelValue,
  (open) => {
    if (open) {
      activeTab.value = props.initialTab;
      void reload();
    }
  },
);

// Announcements count as seen once their tab is shown, not when the drawer opens on another one.
watch([() => props.modelValue, activeTab, announcements], ([open, tab, rows]) => {
  if (open && tab === "announcements") void markAnnouncementSeen(rows);
});
</script>

<style scoped src="./mdBody.css"></style>
<style scoped>
.notice-tabs { margin-right: auto; }
.notice-refresh {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 32px;
  height: 32px;
  padding: 0;
  border: 0;
  border-radius: 9px;
  background: transparent;
  color: #475569;
  font-size: 16px;
  cursor: pointer;
}
.notice-refresh:hover { background: rgba(59, 130, 246, .1); color: #2563eb; }
.notice-refresh:disabled { cursor: default; }
.notice-error { margin-bottom: 12px; }
.notice-list { display: flex; flex-direction: column; gap: 10px; min-height: 160px; }
.notice-empty { padding: 48px 0; color: #94a3b8; font-size: 14px; text-align: center; }

.inbox-bar { display: flex; align-items: center; min-height: 24px; }
.inbox-bar .el-button { font-size: 13px; }
.inbox-settings { margin-left: auto; color: #64748b; }
.inbox-more { align-self: center; }

.notice-item {
  position: relative;
  padding: 11px 14px 12px;
  border: 1px solid rgba(203, 213, 225, .62);
  border-radius: 12px;
  background: rgba(255, 255, 255, .66);
  transition: border-color .18s ease, box-shadow .18s ease;
}
.notice-item.is-pinned { border-color: rgba(147, 197, 253, .7); background: rgba(239, 246, 255, .74); }
.notice-head { display: flex; align-items: flex-start; gap: 10px; }
.notice-head strong { flex: 1 1 auto; min-width: 0; color: #0f172a; font-size: 14px; font-weight: 650; line-height: 1.5; overflow-wrap: anywhere; }
.notice-item:not(.is-message) .notice-head strong { font-size: 16px; }
.notice-meta { display: flex; align-items: center; gap: 4px 8px; flex-wrap: wrap; min-height: 24px; margin-top: 3px; color: #64748b; font-size: 12px; font-variant-numeric: tabular-nums; }
.notice-text { margin-top: 6px; color: #475569; font-size: 13px; line-height: 1.6; overflow-wrap: anywhere; }
.notice-item > .md-body { margin-top: 6px; }
.notice-file { margin-top: 10px; }

/* A message carries the colour of its priority on the left; reading it fades the message. */
.is-message { --accent: #3b82f6; padding-left: 18px; background: rgba(248, 250, 252, .5); }
.is-message.is-low { --accent: #94a3b8; }
.is-message.is-high { --accent: #f59e0b; }
.is-message.is-critical { --accent: #ef4444; }
.is-message.is-unread { background: rgba(255, 255, 255, .88); }
.is-message::before { content: ""; position: absolute; top: 11px; bottom: 11px; left: 6px; width: 3px; border-radius: 3px; background: var(--accent); opacity: .3; }
.is-message.is-unread::before { opacity: 1; }
.is-message:not(.is-unread) .notice-head strong { color: #475569; font-weight: 600; }
.unread-dot { flex: none; width: 7px; height: 7px; margin-top: 7px; border-radius: 50%; background: #3b82f6; }
.notice-actions { display: inline-flex; align-items: center; gap: 12px; margin-left: auto; transition: opacity .16s ease; }
.notice-actions .el-button { height: auto; padding: 0; font-size: 12.5px; }
.notice-actions .el-button + .el-button { margin-left: 0; }

@media (hover: hover) and (pointer: fine) {
  .is-message:hover { border-color: rgba(148, 163, 184, .7); box-shadow: 0 6px 18px -10px rgba(30, 58, 138, .28); }
  .is-message:not(:hover, :focus-within) .notice-actions { opacity: 0; }
}

/* The tabs name what is shown, so the title only appears where the tabs take a row of their own. */
html:not(.is-mobile-ui) .notice-title { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); white-space: nowrap; }
html.is-mobile-ui .notice-title { font-weight: 650; }
html.is-mobile-ui .notice-tabs { order: 1; flex: 0 0 100%; }
html.is-mobile-ui .notice-tabs :deep(.mobile-seg-tab) { padding: 0 10px; }
html.is-mobile-ui .notice-item { background: #ffffff; }
html.is-mobile-ui .notice-item.is-pinned { background: #eff6ff; }
html.is-mobile-ui .is-message:not(.is-unread) { background: #f8fafc; }
</style>
<style>
.notice-drawer > .el-drawer__header { gap: 6px; margin-bottom: 0; padding: 13px 16px 11px 18px; }
.notice-drawer > .el-drawer__body { padding: 8px 18px 20px; }
.notice-drawer .el-drawer__close-btn { align-items: center; justify-content: center; flex: none; width: 32px; height: 32px; }
html.is-mobile-ui .notice-drawer > .el-drawer__header { flex-wrap: wrap; gap: 8px 4px; }
html.is-mobile-ui .notice-drawer > .el-drawer__body { padding-top: 2px !important; }
</style>
