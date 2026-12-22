<template>
  <el-dialog
    :model-value="modelValue"
    width="min(700px, 94vw)"
    append-to-body
    @update:model-value="(v: boolean) => emit('update:modelValue', v)"
  >
    <template #header>
      <div class="watch-title">
        <span class="el-dialog__title">空卡提醒</span>
        <InfoTip :items="rules" :width="320" />
      </div>
    </template>

    <form class="watch-form" @submit.prevent="create">
      <el-radio-group v-model="targetType" aria-label="提醒对象">
        <el-radio-button value="node">节点</el-radio-button>
        <el-radio-button value="gpu_model">GPU 型号</el-radio-button>
      </el-radio-group>
      <el-select v-model="targetValue" class="watch-target" :placeholder="targetType === 'node' ? '选择节点' : '选择型号'" no-data-text="没有可用的 GPU">
        <el-option v-for="option in options" :key="option.value" :label="option.label" :value="option.value" />
      </el-select>
      <el-select v-model="minFree" class="watch-count" aria-label="空闲 GPU 数" :disabled="!selected">
        <el-option v-for="n in selected?.total ?? 1" :key="n" :label="`空闲 ≥ ${n} 张`" :value="n" />
      </el-select>
      <el-button type="primary" native-type="submit" :loading="creating" :disabled="!selected || full">添加</el-button>
    </form>
    <!-- user.gpu.available is a normal-priority event. -->
    <UnboundChannelTip priority="normal" class="watch-tip" @leave="emit('update:modelValue', false)" />

    <div class="watch-head">
      <span>{{ `进行中 ${data?.active_count ?? 0} / ${data?.max_active ?? 0}` }}</span>
      <span v-if="!lacksNotificationBinding" class="watch-channels">
        <span v-if="data && !data.notify_channel_count && inboxState.emailFallback === 'normal'">没有通道订阅，改发邮件</span>
        <span v-else-if="data && !data.notify_channel_count" class="watch-warn">没有通道订阅空卡提醒</span>
        <span v-else>{{ `通知通道 ${data?.notify_channel_count ?? 0}` }}</span>
        <el-button link type="primary" @click="openChannels">管理通道</el-button>
      </span>
    </div>
    <ul v-if="data?.watches.length" class="watch-list">
      <li v-for="w in data.watches" :key="w.id">
        <div class="watch-main">
          <strong :title="w.target_value" translate="no">{{ w.target_type === "node" ? w.target_value : shortGPUModel(w.target_value) }}</strong>
          <span>{{ `空闲 ≥ ${w.min_free_gpus} 张` }}</span>
        </div>
        <div class="watch-state">
          <template v-if="w.status === 'triggered'">
            <el-tag size="small" type="success" effect="light">已触发</el-tag>
            <span>{{ `${w.triggered_node_id} 空闲 ${w.triggered_free_gpus} 张 · ${formatServerDateTime(w.triggered_at || "")}` }}</span>
          </template>
          <template v-else>
            <el-tag size="small" type="info" effect="plain">等待中</el-tag>
            <span>{{ `当前空闲 ${currentFree(w)} 张` }}</span>
          </template>
        </div>
        <el-button link :type="w.status === 'active' ? 'danger' : 'info'" :loading="removingId === w.id" @click="remove(w)">
          {{ w.status === "active" ? "取消" : "移除" }}
        </el-button>
      </li>
    </ul>
    <div v-else class="watch-empty">暂无空卡提醒</div>
  </el-dialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { ElMessage } from "element-plus";
import { ApiClient, type GPUWatchTargetType, type UserGPUWatch, type UserGPUWatchesResp, type UserLiveGPU, type UserLiveNode } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { settingsState } from "../../../lib/settingsStore";
import { shortGPUModel } from "../../../lib/gpuModel";
import { inboxState, lacksNotificationBinding } from "../../../lib/inboxStore";
import { formatServerDateTime } from "../../../lib/time";
import InfoTip from "../../../components/InfoTip.vue";
import UnboundChannelTip from "../../../components/UnboundChannelTip.vue";

// One-shot free-GPU alerts. The targets offered are the user's own nodes and the GPU models
// on them, counting only GPUs the user may use (the controller applies the same rule).
type TargetOption = { value: string; label: string; total: number; free: number };

const props = defineProps<{
  modelValue: boolean;
  nodes: UserLiveNode[];
  data: UserGPUWatchesResp | null;
  // Node to preselect when the dialog opens from a node row.
  nodeId: string;
}>();
const emit = defineEmits<{ (e: "update:modelValue", value: boolean): void; (e: "changed"): void }>();

const rules = [
  "连续两次上报都满足条件时通知一次，之后需要重新添加。",
  "通知写入站内个人消息，并发到已开启通知的浏览器和订阅了“空卡提醒”的通道。",
  "空闲：没有计算进程，且显存占用低于 5%；只统计你可以使用的 GPU。",
];

const router = useRouter();
const targetType = ref<GPUWatchTargetType>("node");
const targetValue = ref("");
const minFree = ref(1);
const creating = ref(false);
const removingId = ref(0);

function usable(gpu: UserLiveGPU): boolean {
  return !gpu.exclusive_other || Boolean(gpu.exclusive_mine);
}

const nodeOptions = computed<TargetOption[]>(() =>
  props.nodes
    .map((node) => {
      const gpus = (node.gpus || []).filter(usable);
      const total = gpus.length;
      return { value: node.node_id, label: `${node.node_id} · ${shortGPUModel(node.gpu_model) || "GPU"} × ${total}`, total, free: gpus.filter((g) => g.idle).length };
    })
    .filter((option) => option.total > 0),
);

// A model alert fires on a single node, so its counts are the best of any one node.
const modelOptions = computed<TargetOption[]>(() => {
  const models = new Map<string, TargetOption & { nodes: number }>();
  for (const node of props.nodes) {
    const onNode = new Map<string, { total: number; free: number }>();
    for (const gpu of (node.gpus || []).filter(usable)) {
      const model = String(gpu.name || node.gpu_model || "").trim();
      if (!model) continue;
      const counts = onNode.get(model) ?? { total: 0, free: 0 };
      counts.total += 1;
      if (gpu.idle) counts.free += 1;
      onNode.set(model, counts);
    }
    for (const [model, counts] of onNode) {
      const entry = models.get(model) ?? { value: model, label: "", total: 0, free: 0, nodes: 0 };
      entry.total = Math.max(entry.total, counts.total);
      entry.free = Math.max(entry.free, counts.free);
      entry.nodes += 1;
      models.set(model, entry);
    }
  }
  return [...models.values()]
    .map((entry) => ({ ...entry, label: `${shortGPUModel(entry.value)} · ${entry.nodes} 个节点` }))
    .sort((a, b) => a.value.localeCompare(b.value));
});

const options = computed(() => (targetType.value === "node" ? nodeOptions.value : modelOptions.value));
const selected = computed(() => options.value.find((option) => option.value === targetValue.value) ?? null);
const full = computed(() => Boolean(props.data) && props.data!.active_count >= props.data!.max_active);

function currentFree(w: UserGPUWatch): number {
  const list = w.target_type === "node" ? nodeOptions.value : modelOptions.value;
  return list.find((option) => option.value === w.target_value)?.free ?? 0;
}

watch(
  () => props.modelValue,
  (open) => {
    if (!open) return;
    if (props.nodeId) {
      targetType.value = "node";
      targetValue.value = props.nodeId;
    }
    minFree.value = 1;
  },
);
// Keep a valid target and count when the type, the target or the live data changes.
watch(
  [options, targetValue],
  () => {
    if (!selected.value) targetValue.value = options.value[0]?.value ?? "";
    if (selected.value && minFree.value > selected.value.total) minFree.value = selected.value.total;
  },
  { immediate: true },
);

const client = () => new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });

async function create(): Promise<void> {
  if (!selected.value || creating.value) return;
  creating.value = true;
  try {
    await client().userCreateGPUWatch({ target_type: targetType.value, target_value: targetValue.value, min_free_gpus: minFree.value });
    ElMessage.success("已添加空卡提醒");
    emit("changed");
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    creating.value = false;
  }
}

async function remove(w: UserGPUWatch): Promise<void> {
  removingId.value = w.id;
  try {
    await client().userRemoveGPUWatch(w.id);
    emit("changed");
  } catch (e: any) {
    ElMessage.error(e?.message ?? String(e));
  } finally {
    removingId.value = 0;
  }
}

function openChannels(): void {
  emit("update:modelValue", false);
  void router.push("/user/notifications?tab=channels");
}
</script>

<style scoped>
.watch-title { display: inline-flex; align-items: center; gap: 2px; }
.watch-form { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.watch-target { flex: 1 1 180px; min-width: 0; }
.watch-count { flex: 0 0 132px; width: 132px; }
.watch-tip { margin-top: 12px; }
.watch-head { display: flex; align-items: center; justify-content: space-between; gap: 6px 12px; flex-wrap: wrap; margin-top: 18px; color: #64748b; font-size: 12.5px; font-variant-numeric: tabular-nums; }
.watch-channels { display: inline-flex; align-items: center; gap: 8px; }
.watch-warn { color: #b45309; }
.watch-list { margin: 8px 0 0; padding: 0; list-style: none; border-top: 1px solid var(--border-color); }
.watch-list li { display: flex; align-items: center; gap: 6px 14px; padding: 10px 2px; border-bottom: 1px solid var(--border-light); }
.watch-main { display: flex; flex: 0 1 190px; flex-direction: column; min-width: 0; line-height: 1.4; }
.watch-main strong { overflow: hidden; color: #0f172a; font-size: 13.5px; text-overflow: ellipsis; white-space: nowrap; }
.watch-main span, .watch-state > span:not(.el-tag) { color: #64748b; font-size: 12.5px; font-variant-numeric: tabular-nums; }
.watch-state { display: flex; flex: 1 1 auto; align-items: center; gap: 4px 8px; flex-wrap: wrap; min-width: 0; }
.watch-empty { padding: 22px 0 6px; color: #94a3b8; font-size: 13px; text-align: center; }
@media (max-width: 620px) {
  .watch-form > .el-radio-group, .watch-target { flex-basis: 100%; }
  .watch-count { flex: 1 1 auto; }
  .watch-main { flex-basis: 40%; }
}
</style>
