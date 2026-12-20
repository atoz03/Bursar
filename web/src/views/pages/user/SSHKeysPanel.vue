<template>
  <el-alert v-if="error" class="keys-alert" type="error" show-icon :closable="false" :title="error" />

  <section class="keys-panel">
    <header class="keys-head">
      <div class="keys-title">
        <strong>SSH 公钥</strong>
        <span v-if="data" class="keys-count">{{ data.keys.length }} / {{ data.max_keys }}</span>
        <InfoTip :items="keyRules" :width="360" />
      </div>
      <div class="keys-actions">
        <el-checkbox v-model="autoSync">增删后自动同步</el-checkbox>
        <el-button type="primary" :disabled="!data || data.keys.length >= data.max_keys" @click="openAdd">添加公钥</el-button>
      </div>
    </header>
    <el-table v-loading="loading && !data" :data="data?.keys ?? []" size="small" row-key="id" empty-text="暂无 SSH 公钥">
      <el-table-column label="名称" min-width="130">
        <template #default="{ row }"><strong translate="no">{{ row.label }}</strong></template>
      </el-table-column>
      <el-table-column label="类型" min-width="120">
        <template #default="{ row }">{{ shortType(row.key_type) }}</template>
      </el-table-column>
      <el-table-column label="SHA256 指纹" min-width="410">
        <template #default="{ row }"><span class="mono">{{ row.fingerprint_sha256 }}</span></template>
      </el-table-column>
      <el-table-column label="添加时间" min-width="150">
        <template #default="{ row }">{{ formatServerDateTime(row.created_at) }}</template>
      </el-table-column>
      <el-table-column label="操作" width="76">
        <template #default="{ row }">
          <el-button link type="danger" :loading="deletingId === row.id" @click="remove(row)">删除</el-button>
        </template>
      </el-table-column>
    </el-table>
  </section>

  <section class="keys-panel">
    <header class="keys-head">
      <div class="keys-title">
        <strong>节点同步</strong>
        <InfoTip :items="syncRules" :width="360" />
      </div>
      <el-button :loading="syncingNode === ALL_NODES" :disabled="!data?.targets.length" @click="sync(ALL_NODES)">同步到全部节点</el-button>
    </header>
    <el-table v-loading="loading && !data" :data="targetPager.rows" size="small" :row-key="targetKey" empty-text="暂无已绑定节点账号">
      <el-table-column label="节点" min-width="110">
        <template #default="{ row }">
          <span class="online-dot" :class="{ on: row.node_online }" :title="row.node_online ? '在线' : '离线'" /><strong>{{ row.node_id }}</strong>
        </template>
      </el-table-column>
      <el-table-column prop="local_username" label="节点账号" min-width="120" />
      <el-table-column label="状态" min-width="220">
        <template #default="{ row }">
          <el-tag size="small" effect="light" :type="STATES[row.state as UserSSHKeySyncState].tag">{{ STATES[row.state as UserSSHKeySyncState].text }}</el-tag>
          <div v-if="row.last_error" class="sync-error" :translate="row.last_error === AGENT_TOO_OLD ? undefined : 'no'">{{ row.last_error }}</div>
        </template>
      </el-table-column>
      <el-table-column label="节点上的公钥" min-width="110">
        <template #default="{ row }">{{ row.synced_at ? `${row.key_count} 把` : "-" }}</template>
      </el-table-column>
      <el-table-column label="最近同步成功" min-width="150">
        <template #default="{ row }">{{ row.synced_at ? formatServerDateTime(row.synced_at) : "-" }}</template>
      </el-table-column>
      <el-table-column label="操作" width="76">
        <template #default="{ row }">
          <el-button link type="primary" :loading="syncingNode === row.node_id" @click="sync(row.node_id)">同步</el-button>
        </template>
      </el-table-column>
    </el-table>
    <TablePager :pager="targetPager" />
  </section>

  <el-dialog v-model="addVisible" title="添加 SSH 公钥" width="min(600px, 94vw)" append-to-body>
    <el-form label-position="top" @submit.prevent="add">
      <el-form-item label="公钥" required>
        <el-input
          v-model="form.publicKey"
          type="textarea"
          :rows="5"
          resize="none"
          spellcheck="false"
          class="key-input"
          placeholder="ssh-ed25519 AAAAC3NzaC1lZDI1NTE5… me@laptop"
        />
      </el-form-item>
      <el-form-item label="名称">
        <el-input v-model="form.label" maxlength="64" placeholder="留空时使用公钥注释" />
      </el-form-item>
      <el-checkbox v-model="autoSync">添加后同步到已绑定节点</el-checkbox>
    </el-form>
    <template #footer>
      <el-button @click="addVisible = false">取消</el-button>
      <el-button type="primary" :loading="adding" :disabled="!form.publicKey.trim()" @click="add">添加</el-button>
    </template>
  </el-dialog>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from "vue";
import { ElMessage, ElMessageBox } from "element-plus";
import { ApiClient, type UserSSHKey, type UserSSHKeySyncState, type UserSSHKeySyncTarget, type UserSSHKeysResp } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { settingsState } from "../../../lib/settingsStore";
import { useClientPager } from "../../../lib/pager";
import { formatServerDateTime } from "../../../lib/time";
import InfoTip from "../../../components/InfoTip.vue";
import TablePager from "../../../components/TablePager.vue";

const ALL_NODES = "*";
const POLL_INTERVAL_MS = 3000;
// The text the controller sends for an agent without key sync (sshKeySyncErrorText in user_ssh_keys.go).
// Any other error is the node's own message and is shown as received.
const AGENT_TOO_OLD = "节点 Agent 版本过旧，尚不支持公钥同步";

const STATES: Record<UserSSHKeySyncState, { text: string; tag: "success" | "warning" | "danger" | "info" }> = {
  never: { text: "未同步", tag: "info" },
  queued: { text: "等待节点执行", tag: "warning" },
  synced: { text: "已同步", tag: "success" },
  outdated: { text: "待同步", tag: "warning" },
  failed: { text: "同步失败", tag: "danger" },
};

const keyRules = computed(() => [
  `支持 ed25519、ECDSA、FIDO（sk-）和 2048 位以上的 RSA 公钥，最多 ${data.value?.max_keys ?? 10} 把。只粘贴 .pub 文件的内容，不要上传私钥。`,
  "删除公钥后，同步完成前它在节点上仍然有效。",
]);
const syncRules = [
  "只改写 ~/.ssh/authorized_keys 中 GPU-OPS MANAGED KEYS 标记之间的内容，你自己添加的公钥保持不变。",
  "离线节点上线后自动执行。节点账号重新开通会重写 authorized_keys，之后需要再同步一次。",
  "解绑节点账号不会移除已同步的公钥；需要移除时，请先删除公钥并同步，再申请解绑。",
];

const data = ref<UserSSHKeysResp | null>(null);
const loading = ref(false);
const error = ref("");
const autoSync = ref(true);
const addVisible = ref(false);
const adding = ref(false);
const deletingId = ref(0);
const syncingNode = ref("");
const form = reactive({ publicKey: "", label: "" });
let pollTimer: ReturnType<typeof setTimeout> | null = null;
let disposed = false;

const targetPager = useClientPager(() => data.value?.targets);
// Offline nodes run the job when they come back, so only online ones are worth polling.
const waiting = computed(() => (data.value?.targets ?? []).some((target) => target.state === "queued" && target.node_online));

const client = () => new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });

function targetKey(row: UserSSHKeySyncTarget): string {
  return `${row.node_id}|${row.local_username}`;
}

function shortType(type: string): string {
  return type.replace(/@openssh\.com$/, "").replace(/^ecdsa-sha2-/, "ecdsa-").replace(/^sk-ecdsa-sha2-/, "sk-ecdsa-");
}

async function load(): Promise<void> {
  if (pollTimer) clearTimeout(pollTimer);
  pollTimer = null;
  loading.value = true;
  try {
    data.value = await client().userSSHKeys();
    error.value = "";
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  } finally {
    loading.value = false;
  }
  if (!disposed && waiting.value) pollTimer = setTimeout(poll, POLL_INTERVAL_MS);
}

function poll(): void {
  if (document.hidden) pollTimer = setTimeout(poll, POLL_INTERVAL_MS);
  else void load();
}

function openAdd(): void {
  form.publicKey = "";
  form.label = "";
  addVisible.value = true;
}

async function add(): Promise<void> {
  if (adding.value || !form.publicKey.trim()) return;
  // The controller rejects private keys too, but this way one never leaves the browser.
  if (/PRIVATE KEY|PuTTY-User-Key-File/.test(form.publicKey)) {
    form.publicKey = "";
    ElMessage.error("这是私钥，没有上传。请粘贴 .pub 文件中的公钥");
    return;
  }
  adding.value = true;
  try {
    const resp = await client().userAddSSHKey({ label: form.label.trim(), public_key: form.publicKey.trim(), sync: autoSync.value });
    addVisible.value = false;
    ElMessage.success(resp.queued ? `已添加公钥，并向 ${resp.queued} 个节点账号下发同步` : "已添加公钥");
    await load();
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    adding.value = false;
  }
}

async function remove(key: UserSSHKey): Promise<void> {
  try {
    await ElMessageBox.confirm(
      autoSync.value ? `删除公钥“${key.label}”，并从已绑定节点移除？` : `删除公钥“${key.label}”？同步之前它在节点上仍然有效。`,
      "删除 SSH 公钥",
      { type: "warning", confirmButtonText: "删除", cancelButtonText: "取消" },
    );
  } catch {
    return;
  }
  deletingId.value = key.id;
  try {
    const resp = await client().userDeleteSSHKey(key.id, autoSync.value);
    ElMessage.success(resp.queued ? `已删除公钥，并向 ${resp.queued} 个节点账号下发同步` : "已删除公钥");
    await load();
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    deletingId.value = 0;
  }
}

async function sync(nodeId: string): Promise<void> {
  syncingNode.value = nodeId;
  try {
    const resp = await client().userSyncSSHKeys(nodeId === ALL_NODES ? [] : [nodeId]);
    ElMessage.success(`已向 ${resp.queued} 个节点账号下发同步`);
    await load();
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    syncingNode.value = "";
  }
}

onMounted(() => {
  void load();
});

onBeforeUnmount(() => {
  disposed = true;
  if (pollTimer) clearTimeout(pollTimer);
});

defineExpose({ load });
</script>

<style scoped>
.keys-alert { margin-bottom: 12px; }
.keys-panel { padding: 14px; border: 1px solid #dbeafe; border-radius: 10px; background: #ffffff; }
.keys-panel + .keys-panel { margin-top: 12px; }
.keys-head { display: flex; align-items: center; justify-content: space-between; gap: 8px 12px; flex-wrap: wrap; margin-bottom: 10px; }
.keys-title { display: inline-flex; align-items: center; gap: 4px; }
.keys-count { margin-left: 4px; color: #64748b; font-size: 12px; font-variant-numeric: tabular-nums; }
.keys-actions { display: inline-flex; align-items: center; gap: 8px 14px; flex-wrap: wrap; }
.mono { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 12px; white-space: nowrap; }
.sync-error { margin-top: 4px; color: #b45309; font-size: 12px; line-height: 1.4; }
.online-dot { display: inline-block; width: 7px; height: 7px; margin-right: 6px; border-radius: 50%; background: #cbd5e1; vertical-align: middle; }
.online-dot.on { background: #10b981; }
.key-input :deep(textarea) { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 12.5px; word-break: break-all; }
</style>
