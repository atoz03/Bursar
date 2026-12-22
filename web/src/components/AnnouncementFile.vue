<template>
  <a class="announce-file" :href="href" target="_blank" :title="announcement.attachment_filename">
    <el-icon><Paperclip /></el-icon>
    <span translate="no">{{ announcement.attachment_filename }}</span>
    <small>{{ fileSizeText(announcement.attachment_size_bytes) }}</small>
  </a>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { Paperclip } from "@element-plus/icons-vue";
import { ApiClient, type Announcement } from "../lib/api";
import { fileSizeText } from "../lib/fileSize";
import { settingsState } from "../lib/settingsStore";

// Download link for the attachment of an announcement that has one.
const props = defineProps<{ announcement: Announcement }>();
const href = computed(() => new ApiClient(settingsState.baseUrl).announcementAttachmentUrl(props.announcement.announcement_id));
</script>

<style scoped>
.announce-file {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  max-width: 100%;
  color: #2563eb;
  font-size: 13px;
  text-decoration: none;
}
.announce-file > span { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.announce-file > small { flex: 0 0 auto; color: #94a3b8; font-size: 12px; }
.announce-file:hover > span { text-decoration: underline; }
</style>
