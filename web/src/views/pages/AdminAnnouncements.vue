<template>
  <el-card>
    <template #header>
      <div class="row">
        <div class="section-title-wrap">
          <span class="section-icon"><el-icon><Bell /></el-icon></span>
          <div class="title">公告管理 <InfoTip :items="['支持 Markdown + LaTeX：行内公式用 $...$，块级公式用 $$...$$；下方预览可直接查看效果。', '发布后用户“公告与用户准则”页面可见']" :width="340" /></div>
        </div>
        <el-button type="primary" :loading="loading" @click="reload">刷新</el-button>
      </div>
    </template>

    <el-alert v-if="error" :title="error" type="error" show-icon class="mb" />

    <el-form label-position="top">
      <el-form-item label="标题"><el-input v-model="title" /></el-form-item>
      <el-form-item label="内容"><el-input v-model="content" type="textarea" :rows="4" /></el-form-item>
      <el-form-item><el-checkbox v-model="pinned">置顶</el-checkbox></el-form-item>
      <el-form-item label="附件">
        <el-upload
          v-model:file-list="attachmentFiles"
          drag
          :auto-upload="false"
          :limit="1"
          :on-exceed="handleAttachmentExceed"
        >
          <el-icon class="el-icon--upload"><UploadFilled /></el-icon>
          <div class="el-upload__text">拖入文件或点击选择</div>
          <template #tip>
            <div class="upload-tip">支持 PDF 等文件，单个附件不超过 30MB。</div>
          </template>
        </el-upload>
      </el-form-item>
      <el-form-item><el-button type="primary" :loading="publishing" @click="publish">发布公告</el-button></el-form-item>
    </el-form>
    <el-card v-if="content.trim()" class="preview-card">
      <template #header>
        <div class="section-inline-title">
          <el-icon><Document /></el-icon>
          <span>Markdown 预览</span>
        </div>
      </template>
      <div class="md-body" v-html="renderMarkdown(content)" />
    </el-card>

    <el-table :data="rowsPager.rows" stripe>
      <el-table-column prop="announcement_id" label="ID" width="80" />
      <el-table-column prop="title" label="标题" width="220" />
      <el-table-column prop="pinned" label="置顶" width="80">
        <template #default="{row}">{{ row.pinned ? '是' : '否' }}</template>
      </el-table-column>
      <el-table-column prop="created_by" label="发布人" width="120" />
      <el-table-column prop="created_at" label="发布时间" width="180" :formatter="tableTimeFormatter" />
      <el-table-column label="附件" min-width="180">
        <template #default="{ row }">
          <el-link v-if="row.attachment_filename" type="primary" :href="announcementAttachmentUrl(row)" target="_blank">
            <el-icon><Download /></el-icon>
            <span>{{ row.attachment_filename }}</span>
          </el-link>
          <span v-else class="muted">无</span>
        </template>
      </el-table-column>
      <el-table-column label="内容" min-width="260">
        <template #default="{ row }">
          <div class="md-body" v-html="renderMarkdown(row.content)" />
        </template>
      </el-table-column>
      <el-table-column label="操作" width="120">
        <template #default="{row}">
          <el-button type="danger" size="small" @click="remove(row.announcement_id)">删除</el-button>
        </template>
      </el-table-column>
    </el-table>
    <TablePager :pager="rowsPager" />
  </el-card>
</template>

<script setup lang="ts">
import { ref } from "vue";
import TablePager from "../../components/TablePager.vue";
import { useClientPager } from "../../lib/pager";
import { genFileId, type UploadProps, type UploadRawFile, type UploadUserFile } from "element-plus";
import { ApiClient, type Announcement } from "../../lib/api";
import { settingsState } from "../../lib/settingsStore";
import { authState } from "../../lib/authStore";
import { renderMarkdown } from "../../lib/markdown";
import { Bell, Document, Download, UploadFilled } from "@element-plus/icons-vue";
import InfoTip from "../../components/InfoTip.vue";
import { formatServerDateTime } from "../../lib/time";

const loading = ref(false);
const publishing = ref(false);
const error = ref("");
const rows = ref<Announcement[]>([]);
const rowsPager = useClientPager(() => rows.value);
const title = ref("");
const content = ref("");
const pinned = ref(false);
const attachmentFiles = ref<UploadUserFile[]>([]);

function tableTimeFormatter(_: unknown, __: unknown, cellValue: unknown): string {
  return formatServerDateTime(String(cellValue ?? ""));
}

function client() {
  return new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
}

function announcementAttachmentUrl(row: Announcement): string {
  return client().announcementAttachmentUrl(row.announcement_id);
}

const handleAttachmentExceed: UploadProps["onExceed"] = (files) => {
  const rawFile = files[0] as UploadRawFile | undefined;
  if (!rawFile) return;
  rawFile.uid = genFileId();
  attachmentFiles.value = [
    {
      name: rawFile.name || "attachment",
      raw: rawFile,
      uid: rawFile.uid,
    },
  ];
};

async function reload() {
  loading.value = true;
  error.value = "";
  try {
    const r = await client().announcements(50);
    rows.value = r.announcements ?? [];
  } catch (e: any) {
    error.value = e?.body ? `${e.message}\n${e.body}` : (e?.message ?? String(e));
  } finally {
    loading.value = false;
  }
}

async function publish() {
  publishing.value = true;
  error.value = "";
  try {
    const attachment = (attachmentFiles.value[0]?.raw as File | undefined) || null;
    if (attachment && attachment.size > 30 * 1024 * 1024) {
      error.value = "附件不能超过 30MB";
      return;
    }
    await client().adminCreateAnnouncement({ title: title.value.trim(), content: content.value.trim(), pinned: pinned.value, attachment });
    title.value = "";
    content.value = "";
    pinned.value = false;
    attachmentFiles.value = [];
    await reload();
  } catch (e: any) {
    error.value = e?.body ? `${e.message}\n${e.body}` : (e?.message ?? String(e));
  } finally {
    publishing.value = false;
  }
}

async function remove(id: number) {
  error.value = "";
  try {
    await client().adminDeleteAnnouncement(id);
    await reload();
  } catch (e: any) {
    error.value = e?.body ? `${e.message}\n${e.body}` : (e?.message ?? String(e));
  }
}

reload();
</script>

<style scoped>
.row { display: flex; justify-content: space-between; align-items: center; }
.section-title-wrap { display: inline-flex; align-items: center; gap: 10px; }
.section-icon {
  width: 26px;
  height: 26px;
  border-radius: 8px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  color: #dbeafe;
  background: linear-gradient(135deg, #1d4ed8, #2563eb);
}
.section-inline-title { display: inline-flex; align-items: center; gap: 8px; }
.title { font-weight: 700; }
.mb { margin-bottom: 12px; }
.preview-card { margin-bottom: 12px; }
.upload-tip, .muted { color: #64748b; font-size: 12px; }
.el-link { gap: 4px; }
.md-body :deep(p) { margin: 6px 0; }
.md-body :deep(h1), .md-body :deep(h2), .md-body :deep(h3), .md-body :deep(h4) { margin: 8px 0; }
.md-body :deep(ul) { padding-left: 18px; margin: 6px 0; }
.md-body :deep(code) { background: #f1f5f9; padding: 1px 4px; border-radius: 4px; }
.md-body :deep(blockquote) { margin: 6px 0; padding-left: 10px; color: #475569; border-left: 3px solid #cbd5e1; }
</style>
