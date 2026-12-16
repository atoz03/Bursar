<template>
  <div class="user-fun-page">
    <el-card class="user-fun-card notice-card">
      <template #header>
        <div class="row">
          <div>
            <h2 class="user-fun-head-title">公告与用户准则</h2>
          </div>
          <el-button :loading="loading" type="primary" @click="reload">刷新</el-button>
        </div>
      </template>

      <el-alert v-if="error" :title="error" type="error" show-icon class="mb" />

      <el-card class="mb">
        <template #header>
          <div class="row">
            <b>公告通知</b>
            <el-tag type="info">共 {{ announcements.length }} 条</el-tag>
          </div>
        </template>
        <div v-if="announcements.length === 0" class="empty-tip">暂无公告</div>
        <div v-for="a in announcements" :key="a.announcement_id" class="ann-item">
          <div class="ann-head">
            <div class="ann-title">{{ a.pinned ? "📌 " : "" }}{{ a.title }}</div>
            <div class="ann-time">发布时间：{{ fmtTime(a.created_at) }}</div>
          </div>
          <div class="md-body" v-html="renderMarkdown(a.content)" />
          <el-link v-if="a.attachment_filename" type="primary" :href="announcementAttachmentUrl(a)" target="_blank" class="ann-attachment">
            下载附件：{{ a.attachment_filename }}
          </el-link>
        </div>
      </el-card>

      <el-card>
        <template #header><b>用户准则</b></template>
        <div class="md-body" v-html="renderMarkdown(guidelineContent)" />
      </el-card>
    </el-card>
  </div>
</template>

<script setup lang="ts">
import { ref } from "vue";
import { ApiClient, type Announcement } from "../../lib/api";
import { settingsState } from "../../lib/settingsStore";
import { authState } from "../../lib/authStore";
import { renderMarkdown } from "../../lib/markdown";
import { formatServerDateTime, toServerEpochMs } from "../../lib/time";

const loading = ref(false);
const error = ref("");
const guidelineContent = ref("正在加载用户准则...");
const announcements = ref<Announcement[]>([]);

function noticeSeenKey(): string {
  const u = String(authState.username || "").trim() || "anonymous";
  return `gpuops_seen_announcement_ts_${u}`;
}

function fmtTime(v: string): string {
  return formatServerDateTime(v);
}

function announcementAttachmentUrl(row: Announcement): string {
  return new ApiClient(settingsState.baseUrl).announcementAttachmentUrl(row.announcement_id);
}

async function markAnnouncementSeen(rows: Announcement[]) {
  if (!rows.length) return;
  const maxId = rows.reduce((acc, x) => Math.max(acc, Number(x.announcement_id || 0)), 0);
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
    const [gRes, aRes] = await Promise.allSettled([client.guideline(), client.announcements(100)]);
    const errs: string[] = [];
    if (gRes.status === "fulfilled") {
      guidelineContent.value = String(gRes.value.content || "").trim() || "暂无用户准则，请联系管理员。";
    } else {
      errs.push(gRes.reason?.message ?? String(gRes.reason));
    }
    if (aRes.status === "fulfilled") {
      announcements.value = aRes.value.announcements ?? [];
      void markAnnouncementSeen(announcements.value);
    } else {
      errs.push(aRes.reason?.message ?? String(aRes.reason));
    }
    if (errs.length > 0) {
      error.value = errs.join("；");
    }
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    loading.value = false;
  }
}

reload();
</script>

<style scoped>
.notice-card {
  min-height: 520px;
}
.row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.mb {
  margin-bottom: 12px;
}
.empty-tip {
  color: #64748b;
  font-size: 14px;
}
.ann-item {
  padding: 10px 0;
  border-bottom: 1px solid #e2e8f0;
}
.ann-item:last-child {
  border-bottom: none;
}
.ann-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}
.ann-title {
  font-weight: 700;
  color: #0f172a;
}
.ann-time {
  font-size: 12px;
  color: #64748b;
}
.ann-attachment {
  margin-top: 6px;
}
.md-body :deep(p) { margin: 6px 0; color:#334155; }
.md-body :deep(h1), .md-body :deep(h2), .md-body :deep(h3), .md-body :deep(h4) { margin: 8px 0; color:#0f172a; }
.md-body :deep(ul), .md-body :deep(ol) { padding-left: 18px; margin: 6px 0; color:#334155; }
.md-body :deep(code) { background: #f1f5f9; padding: 1px 4px; border-radius: 4px; }
</style>
