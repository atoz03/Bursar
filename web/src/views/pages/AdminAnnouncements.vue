<template>
  <div class="announce-page">
    <section class="ops-page-hero">
      <div class="ops-hero-copy">
        <div class="ops-title-row">
          <span class="ops-hero-icon"><el-icon><Bell /></el-icon></span>
          <h1>公告管理</h1>
          <InfoTip :items="LIST_RULES" :width="320" />
        </div>
      </div>
      <div class="ops-hero-actions">
        <InfoTip v-if="isMobile" :items="LIST_RULES" :width="300" />
        <el-button :loading="loading" @click="reload">
          <el-icon v-if="!loading"><Refresh /></el-icon>
          <span>刷新</span>
        </el-button>
        <el-button type="primary" @click="openCreate">
          <el-icon><Plus /></el-icon>
          <span>新建公告</span>
        </el-button>
      </div>
    </section>

    <el-alert v-if="error" :title="error" type="error" show-icon :closable="false" />

    <el-card class="announce-card">
      <el-table
        v-if="!isMobile"
        :data="rowsPager.rows"
        row-key="announcement_id"
        :row-class-name="rowClass"
        :empty-text="loading ? '加载中' : '暂无公告'"
      >
        <el-table-column label="置顶" width="76">
          <template #default="{ row }">
            <el-switch
              :model-value="row.pinned"
              size="small"
              :loading="pinning.has(row.announcement_id)"
              aria-label="置顶"
              @change="togglePinned(row)"
            />
          </template>
        </el-table-column>
        <el-table-column label="标题" min-width="330">
          <template #default="{ row }">
            <div class="announce-title" translate="no" :title="row.title">{{ row.title }}</div>
            <div class="announce-preview" translate="no">{{ markdownPlainText(row.content) }}</div>
          </template>
        </el-table-column>
        <el-table-column label="附件" min-width="170">
          <template #default="{ row }">
            <AnnouncementFile v-if="row.attachment_filename" :announcement="row" />
            <span v-else class="muted">-</span>
          </template>
        </el-table-column>
        <el-table-column label="发布" width="176">
          <template #default="{ row }">
            <div class="announce-time">{{ formatServerMinute(row.created_at) }}</div>
            <div class="announce-meta" translate="no">{{ `#${row.announcement_id} · ${row.created_by}` }}</div>
            <div v-if="row.updated_at !== row.created_at" class="announce-meta">{{ `更新 ${formatServerMinute(row.updated_at)}` }}</div>
          </template>
        </el-table-column>
        <el-table-column label="操作" width="184">
          <template #default="{ row }">
            <div class="announce-actions">
              <el-button circle size="small" title="上移" aria-label="上移" :disabled="!neighbour(row, -1)" @click="move(row, -1)"><el-icon><ArrowUp /></el-icon></el-button>
              <el-button circle size="small" title="下移" aria-label="下移" :disabled="!neighbour(row, 1)" @click="move(row, 1)"><el-icon><ArrowDown /></el-icon></el-button>
              <el-button link type="primary" @click="openEdit(row)">编辑</el-button>
              <el-popconfirm title="删除这条公告？" confirm-button-text="删除" confirm-button-type="danger" cancel-button-text="取消" width="200" @confirm="remove(row)">
                <template #reference><el-button link type="danger" :loading="removingId === row.announcement_id">删除</el-button></template>
              </el-popconfirm>
            </div>
          </template>
        </el-table-column>
      </el-table>

      <template v-else>
        <div v-if="!rows.length" class="mobile-empty-box">{{ loading ? "加载中" : "暂无公告" }}</div>
        <div class="mobile-card-list">
          <div v-for="row in rowsPager.rows" :key="row.announcement_id" class="mobile-item-card" :class="{ 'is-pinned': row.pinned }">
            <div class="announce-title" translate="no">{{ row.title }}</div>
            <div class="announce-preview" translate="no">{{ markdownPlainText(row.content) }}</div>
            <AnnouncementFile v-if="row.attachment_filename" :announcement="row" />
            <div class="mobile-item-kv">
              <span>{{ formatServerMinute(row.created_at) }}</span>
              <span translate="no">{{ `#${row.announcement_id} · ${row.created_by}` }}</span>
              <span v-if="row.updated_at !== row.created_at">{{ `更新 ${formatServerMinute(row.updated_at)}` }}</span>
            </div>
            <div class="announce-actions">
              <label class="announce-pin">
                <el-switch :model-value="row.pinned" size="small" :loading="pinning.has(row.announcement_id)" @change="togglePinned(row)" />
                <span>置顶</span>
              </label>
              <el-button circle aria-label="上移" :disabled="!neighbour(row, -1)" @click="move(row, -1)"><el-icon><ArrowUp /></el-icon></el-button>
              <el-button circle aria-label="下移" :disabled="!neighbour(row, 1)" @click="move(row, 1)"><el-icon><ArrowDown /></el-icon></el-button>
              <el-button link type="primary" @click="openEdit(row)">编辑</el-button>
              <el-popconfirm title="删除这条公告？" confirm-button-text="删除" confirm-button-type="danger" cancel-button-text="取消" width="200" @confirm="remove(row)">
                <template #reference><el-button link type="danger" :loading="removingId === row.announcement_id">删除</el-button></template>
              </el-popconfirm>
            </div>
          </div>
        </div>
      </template>
      <TablePager :pager="rowsPager" />
    </el-card>

    <!-- Only the buttons close it: Esc also cancels a Chinese input composition. -->
    <el-dialog
      v-model="editorVisible"
      :title="editing ? '编辑公告' : '新建公告'"
      width="min(1080px, 94vw)"
      top="7vh"
      append-to-body
      :close-on-click-modal="false"
      :close-on-press-escape="false"
    >
      <el-form label-position="top" class="compact-form announce-form" @submit.prevent>
        <el-form-item label="标题">
          <el-input v-model="draft.title" maxlength="200" show-word-limit />
        </el-form-item>
        <div class="content-grid">
          <div class="content-label">
            正文<InfoTip :items="CONTENT_RULES" :width="300" />
            <GlassTabs v-if="isMobile" v-model="contentView" :items="CONTENT_VIEWS" aria-label="正文" />
          </div>
          <div v-if="!isMobile" class="content-label">预览</div>
          <el-input v-show="!isMobile || contentView === 'edit'" v-model="draft.content" type="textarea" class="content-input" resize="none" aria-label="正文" />
          <div v-show="!isMobile || contentView === 'preview'" class="content-preview md-body" v-html="renderMarkdown(draft.content)" />
        </div>
        <div class="content-options">
          <el-form-item label="置顶"><el-switch v-model="draft.pinned" /></el-form-item>
          <el-form-item v-if="editing">
            <template #label>排序值<InfoTip :items="ORDER_RULES" :width="300" /></template>
            <el-input-number v-model="draft.sortOrder" :min="-1000000" :max="1000000" :precision="0" />
          </el-form-item>
          <el-form-item v-if="!editing" label="附件" class="option-file">
            <el-upload v-model:file-list="attachmentFiles" drag :auto-upload="false" :show-file-list="false" :limit="1" :on-exceed="replaceAttachment">
              <template v-if="attachmentFiles.length">
                <el-icon><Paperclip /></el-icon>
                <span class="file-name" translate="no">{{ attachmentFiles[0].name }}</span>
                <small>{{ fileSizeText(attachmentFiles[0].raw?.size) }}</small>
                <el-button link type="danger" @click.stop="attachmentFiles = []">移除</el-button>
              </template>
              <template v-else>
                <el-icon><UploadFilled /></el-icon>
                <span>拖入文件或点击选择，不超过 30MB</span>
              </template>
            </el-upload>
          </el-form-item>
          <el-form-item v-else-if="editing.attachment_filename" label="附件" class="option-file">
            <AnnouncementFile :announcement="editing" />
          </el-form-item>
        </div>
      </el-form>
      <template #footer>
        <el-button @click="editorVisible = false">取消</el-button>
        <el-button type="primary" :loading="saving" :disabled="!draft.title.trim() || !draft.content.trim()" @click="save">
          {{ editing ? "保存" : "发布公告" }}
        </el-button>
      </template>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { computed, reactive, ref } from "vue";
import { ElMessage, genFileId, type UploadProps, type UploadRawFile, type UploadUserFile } from "element-plus";
import { ArrowDown, ArrowUp, Bell, Paperclip, Plus, Refresh, UploadFilled } from "@element-plus/icons-vue";
import AnnouncementFile from "../../components/AnnouncementFile.vue";
import GlassTabs from "../../components/GlassTabs.vue";
import InfoTip from "../../components/InfoTip.vue";
import TablePager from "../../components/TablePager.vue";
import { ApiClient, type Announcement } from "../../lib/api";
import { authState } from "../../lib/authStore";
import { deviceState } from "../../lib/device";
import { fileSizeText } from "../../lib/fileSize";
import { markdownPlainText, renderMarkdown } from "../../lib/markdown";
import { useClientPager } from "../../lib/pager";
import { settingsState } from "../../lib/settingsStore";
import { formatServerMinute } from "../../lib/time";

const LIST_RULES = [
  "置顶公告排在最前；上移、下移只在置顶公告之间或未置顶公告之间进行。",
  "新公告排在所在分组的第一位。",
  "只有发布会通知用户，编辑、置顶和排序不会。",
];
const CONTENT_RULES = ["支持 Markdown 与 LaTeX：行内公式用 $...$，块级公式用 $$...$$。"];
const ORDER_RULES = ["同一分组内数值大的在前，相同时新发布的在前。", "上移或下移会把两组的数值重新编号。"];
const CONTENT_VIEWS = [
  { key: "edit" as const, label: "编辑" },
  { key: "preview" as const, label: "预览" },
];
const MAX_ATTACHMENT_BYTES = 30 * 1024 * 1024;

const isMobile = computed(() => deviceState.isMobile);
const loading = ref(false);
const error = ref("");
const rows = ref<Announcement[]>([]);
const rowsPager = useClientPager(() => rows.value);
const pinning = reactive(new Set<number>());
const removingId = ref(0);

function client() {
  return new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
}

function errorText(e: any): string {
  return e?.message ?? String(e);
}

function rowClass({ row }: { row: Announcement }): string {
  return row.pinned ? "is-pinned" : "";
}

// Raised by every load and every move: an answer requested before the latest one would
// undo a move on screen, so it is dropped.
let revision = 0;

async function reload() {
  const started = ++revision;
  loading.value = true;
  try {
    const r = await client().announcements(1000);
    if (started !== revision) return;
    rows.value = r.announcements ?? [];
    error.value = "";
  } catch (e) {
    if (started === revision) error.value = errorText(e);
  } finally {
    if (started === revision) loading.value = false;
  }
}

async function togglePinned(row: Announcement) {
  pinning.add(row.announcement_id);
  try {
    await client().adminUpdateAnnouncement(row.announcement_id, { pinned: !row.pinned });
    await reload();
  } catch (e) {
    ElMessage.error(errorText(e));
  } finally {
    pinning.delete(row.announcement_id);
  }
}

// The announcement above or below in the same group.
function neighbour(row: Announcement, offset: -1 | 1): Announcement | undefined {
  const other = rows.value[rows.value.indexOf(row) + offset];
  return other?.pinned === row.pinned ? other : undefined;
}

// Moves show at once and are saved one after another, so quick clicks all count.
let saves: Promise<void> = Promise.resolve();
let unsaved = 0;

function move(row: Announcement, offset: -1 | 1) {
  const other = neighbour(row, offset);
  if (!other) return;
  const from = rows.value.indexOf(row);
  rows.value.splice(from, 1);
  rows.value.splice(from + offset, 0, row);
  revision += 1;
  loading.value = false;
  unsaved += 1;
  const pair = offset < 0 ? [row, other] : [other, row];
  saves = saves.then(async () => {
    try {
      await client().adminReorderAnnouncements(pair.map((a) => a.announcement_id));
    } catch (e) {
      ElMessage.error(errorText(e));
    }
    unsaved -= 1;
    if (!unsaved) await reload();
  });
}

async function remove(row: Announcement) {
  removingId.value = row.announcement_id;
  try {
    await client().adminDeleteAnnouncement(row.announcement_id);
    await reload();
  } catch (e) {
    ElMessage.error(errorText(e));
  } finally {
    removingId.value = 0;
  }
}

// ---------- Editor ----------

const editorVisible = ref(false);
const editing = ref<Announcement | null>(null);
const saving = ref(false);
const contentView = ref<"edit" | "preview">("edit");
const attachmentFiles = ref<UploadUserFile[]>([]);
const draft = reactive({ title: "", content: "", pinned: false, sortOrder: 0 as number | undefined });

function clearDraft() {
  Object.assign(draft, { title: "", content: "", pinned: false, sortOrder: 0 });
  attachmentFiles.value = [];
}

// A text that was closed without publishing is still there the next time.
function openCreate() {
  if (editing.value) clearDraft();
  editing.value = null;
  contentView.value = "edit";
  editorVisible.value = true;
}

function openEdit(row: Announcement) {
  editing.value = row;
  Object.assign(draft, { title: row.title, content: row.content, pinned: row.pinned, sortOrder: row.sort_order });
  contentView.value = "edit";
  editorVisible.value = true;
}

const replaceAttachment: UploadProps["onExceed"] = (files) => {
  const raw = files[0] as UploadRawFile | undefined;
  if (!raw) return;
  raw.uid = genFileId();
  attachmentFiles.value = [{ name: raw.name || "attachment", raw, uid: raw.uid }];
};

async function publish(title: string, content: string): Promise<boolean> {
  const attachment = (attachmentFiles.value[0]?.raw as File | undefined) ?? null;
  if (attachment && attachment.size > MAX_ATTACHMENT_BYTES) {
    ElMessage.error("附件不能超过 30MB");
    return false;
  }
  await client().adminCreateAnnouncement({ title, content, pinned: draft.pinned, attachment });
  clearDraft();
  ElMessage.success("公告已发布");
  return true;
}

// Sends only what changed, so a move made meanwhile is not undone.
async function update(row: Announcement, title: string, content: string) {
  const patch: Parameters<ApiClient["adminUpdateAnnouncement"]>[1] = {};
  if (title !== row.title) patch.title = title;
  if (content !== row.content) patch.content = content;
  if (draft.pinned !== row.pinned) patch.pinned = draft.pinned;
  if (typeof draft.sortOrder === "number" && draft.sortOrder !== row.sort_order) patch.sort_order = draft.sortOrder;
  if (Object.keys(patch).length) await client().adminUpdateAnnouncement(row.announcement_id, patch);
}

async function save() {
  const title = draft.title.trim();
  const content = draft.content.trim();
  saving.value = true;
  try {
    if (editing.value) await update(editing.value, title, content);
    else if (!(await publish(title, content))) return;
    editorVisible.value = false;
    await reload();
  } catch (e) {
    ElMessage.error(errorText(e));
  } finally {
    saving.value = false;
  }
}

void reload();
</script>

<style scoped src="./notifications/compactForm.css"></style>
<style scoped src="../../components/mdBody.css"></style>
<style scoped>
.announce-page { display: flex; flex-direction: column; gap: 16px; min-width: 0; }

.announce-title {
  color: #0f172a;
  font-size: 14px;
  font-weight: 650;
  line-height: 1.45;
  overflow-wrap: anywhere;
}
.announce-preview {
  display: -webkit-box;
  margin-top: 3px;
  overflow: hidden;
  color: #64748b;
  font-size: 12.5px;
  line-height: 1.5;
  overflow-wrap: anywhere;
  -webkit-box-orient: vertical;
  -webkit-line-clamp: 2;
}
.announce-time { color: #334155; font-variant-numeric: tabular-nums; }
.announce-meta { color: #94a3b8; font-size: 12px; font-variant-numeric: tabular-nums; }
.muted { color: #94a3b8; }

.announce-actions { display: flex; align-items: center; gap: 6px; }
.announce-actions .el-button + .el-button { margin-left: 0; }
.announce-actions .is-link { margin-left: 4px; }

.announce-card :deep(tr.is-pinned > td.el-table__cell) { background: rgba(239, 246, 255, .62) !important; }

.announce-form :deep(.el-form-item) { margin-bottom: 14px; }
.content-grid { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); gap: 6px 16px; margin-bottom: 14px; }
.content-label { display: flex; align-items: center; height: 22px; color: #475569; font-size: 14px; font-weight: 600; }
.content-input :deep(.el-textarea__inner),
.content-preview { height: min(400px, 44vh); }
.content-input :deep(.el-textarea__inner) { padding: 10px 12px; font-size: 13.5px; line-height: 1.6; }
.content-preview {
  padding: 4px 14px;
  overflow-y: auto;
  border-radius: 9px;
  background: rgba(248, 250, 252, .72);
  box-shadow: 0 0 0 1px #e2e8f0 inset;
}
.content-options { display: flex; flex-wrap: wrap; gap: 0 28px; }
/* The dialog is wide enough to lie over the dark menu, where the usual grey disappears. */
.content-options .el-switch { --el-switch-off-color: #bcc6d4; }
.content-options :deep(.el-form-item) { margin-bottom: 0; }
.content-options :deep(.el-form-item__content) { min-height: 42px; }
.content-options .option-file { flex: 1 1 320px; min-width: 0; }
.option-file :deep(:is(.el-upload, .el-upload-dragger)) { width: 100%; }
.option-file > :deep(.el-form-item__content > div) { width: 100%; }
.option-file :deep(.el-upload-dragger) {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  height: 42px;
  padding: 0 14px;
  border-radius: 9px;
  background: rgba(255, 255, 255, .62);
  color: #64748b;
  font-size: 13px;
  line-height: 1.4;
}
.option-file :deep(.el-upload-dragger .el-icon) { flex: 0 0 auto; margin: 0; color: #3b82f6; font-size: 18px; }
.option-file .file-name { min-width: 0; overflow: hidden; color: #0f172a; text-overflow: ellipsis; white-space: nowrap; }
.option-file small { flex: 0 0 auto; }
.el-dialog .el-button.is-disabled { opacity: .5; }

html.is-mobile-ui .mobile-item-card.is-pinned { border-color: #bfdbfe; background: #eff6ff; }
html.is-mobile-ui .announce-file { margin-top: 7px; }
html.is-mobile-ui .announce-card .announce-actions { margin-top: 9px; gap: 8px; }
html.is-mobile-ui .announce-pin { display: inline-flex; align-items: center; gap: 6px; margin-right: auto; color: #475569; font-size: 13px; }
html.is-mobile-ui .content-grid { grid-template-columns: minmax(0, 1fr); }
html.is-mobile-ui .content-label { height: 40px; }
html.is-mobile-ui .content-label .mobile-seg-tabs { margin-left: auto; }
html.is-mobile-ui .content-input :deep(.el-textarea__inner),
html.is-mobile-ui .content-preview { height: 32vh; }
html.is-mobile-ui .content-options { gap: 14px 28px; }
html.is-mobile-ui .content-options .option-file { flex-basis: 100%; }
</style>
