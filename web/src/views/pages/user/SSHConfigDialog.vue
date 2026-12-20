<template>
  <el-dialog
    :model-value="modelValue"
    title="导出 SSH 配置"
    width="min(680px, 94vw)"
    append-to-body
    @update:model-value="(v: boolean) => emit('update:modelValue', v)"
  >
    <el-form label-width="96px" class="ssh-config-form">
      <el-form-item label="节点">
        <el-select v-model="selectedKeys" multiple collapse-tags collapse-tags-tooltip class="full" placeholder="选择节点账号">
          <el-option v-for="entry in entries" :key="entry.key" :label="`${entry.nodeId} · ${entry.user}`" :value="entry.key" />
        </el-select>
      </el-form-item>
      <el-form-item label="IdentityFile">
        <el-input v-model="identityFile" class="full" placeholder="~/.ssh/id_ed25519" clearable />
      </el-form-item>
      <el-form-item label="附加项">
        <el-checkbox v-model="includeKeepAlive">ServerAliveInterval 60</el-checkbox>
      </el-form-item>
    </el-form>
    <pre class="ssh-config-preview" translate="no">{{ configText }}</pre>
    <template #footer>
      <el-button @click="emit('update:modelValue', false)">关闭</el-button>
      <el-button :disabled="!selectedEntries.length" @click="download">
        <el-icon><Download /></el-icon>
        下载
      </el-button>
      <el-button type="primary" :disabled="!selectedEntries.length" @click="copy">
        <el-icon><DocumentCopy /></el-icon>
        复制
      </el-button>
    </template>
  </el-dialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { ElMessage } from "element-plus";
import { DocumentCopy, Download } from "@element-plus/icons-vue";
import type { UserLiveNode } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { writeClipboardText } from "../../../lib/clipboard";
import { saveBlob } from "../../../lib/download";
import { buildSSHConfig, sshConfigEntries } from "./sshConfig";

const props = defineProps<{ modelValue: boolean; nodes: UserLiveNode[] }>();
const emit = defineEmits<{ (e: "update:modelValue", value: boolean): void }>();

const identityFile = ref("~/.ssh/id_ed25519");
const includeKeepAlive = ref(true);
const selectedKeys = ref<string[]>([]);

const entries = computed(() => sshConfigEntries(props.nodes));
const selectedEntries = computed(() => entries.value.filter((entry) => selectedKeys.value.includes(entry.key)));

watch(
  () => [props.modelValue, entries.value.map((entry) => entry.key).join("|")],
  () => {
    if (props.modelValue) selectedKeys.value = entries.value.map((entry) => entry.key);
  },
  { immediate: true },
);

const configText = computed(() =>
  buildSSHConfig(selectedEntries.value, {
    identityFile: identityFile.value,
    includeKeepAlive: includeKeepAlive.value,
    platformName: authState.platformName,
    generatedAt: new Date(),
  }),
);

async function copy(): Promise<void> {
  try {
    await writeClipboardText(configText.value);
    ElMessage.success("已复制 SSH 配置");
  } catch {
    ElMessage.error("复制失败，请手动复制");
  }
}

function download(): void {
  saveBlob(new Blob([configText.value], { type: "text/plain;charset=utf-8" }), "ssh_config");
}
</script>

<style scoped>
.ssh-config-form .full { width: 100%; }
.ssh-config-form :deep(.el-checkbox) { margin-right: 18px; }
.ssh-config-preview {
  margin: 4px 0 0;
  max-height: 320px;
  overflow: auto;
  padding: 12px 14px;
  border: 1px solid rgba(148, 163, 184, .3);
  border-radius: 12px;
  background: #0f172a;
  color: #e2e8f0;
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 12.5px;
  line-height: 1.6;
  white-space: pre;
}
</style>
