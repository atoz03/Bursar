<template>
  <div class="ssh-banner-panel">
    <el-alert v-if="error" :title="error" type="error" show-icon :closable="false" />

    <el-card class="mode-card">
      <div class="mode-row">
        <el-switch
          size="large"
          :model-value="data?.enabled ?? false"
          :loading="savingEnabled"
          :disabled="!data"
          aria-label="启用动态 SSH 登录横幅"
          @change="(on: any) => setEnabled(Boolean(on))"
        />
        <span class="mode-name">动态 SSH 登录横幅<InfoTip :items="MODE_RULES" :width="340" /></span>
        <el-tag v-if="data" :type="data.enabled ? 'success' : 'info'" effect="light" round>
          {{ data.enabled ? "已启用" : "未启用" }}
        </el-tag>
        <span v-if="data" class="mode-hint">
          {{ data.enabled ? "节点登录时显示统一横幅，旧的静态横幅会自动停用" : "未启用时节点不显示集群横幅，个人未读消息不受影响" }}
        </span>
      </div>
    </el-card>

    <el-card>
      <template #header>
        <div class="card-head">
          <span class="card-title">横幅内容<InfoTip :items="CONTENT_RULES" :width="340" /></span>
        </div>
      </template>

      <div class="form-grid">
        <div class="form-row">
          <label class="form-label">横幅标题</label>
          <el-input v-model="draft.title" :maxlength="80" style="width: 260px" :placeholder="platformName" aria-label="横幅标题" />
        </div>

        <div class="form-row">
          <label class="form-label">副标题</label>
          <el-input v-model="draft.subtitle" :maxlength="80" style="width: 320px" placeholder="集群使用规范与提醒" aria-label="副标题" />
        </div>

        <div class="form-row form-row-top">
          <label class="form-label">配色主题</label>
          <div class="theme-grid" role="radiogroup" aria-label="配色主题">
            <button
              v-for="theme in THEMES"
              :key="theme.key"
              type="button"
              class="theme-chip"
              :class="{ active: draft.theme === theme.key }"
              role="radio"
              :aria-checked="draft.theme === theme.key"
              :aria-label="theme.label"
              @click="draft.theme = theme.key"
            >
              <span class="theme-swatch" :style="{ background: theme.border, color: theme.title }">Aa</span>
              <span class="theme-name">{{ theme.label }}</span>
            </button>
          </div>
        </div>

        <div class="form-row form-row-top">
          <label class="form-label">字符画</label>
          <div class="art-editor">
            <el-input
              v-model="draft.asciiArt"
              type="textarea"
              :rows="8"
              resize="vertical"
              class="art-input"
              placeholder="可粘贴任意 ASCII / Unicode 块字字符画，最多 12 行、每行 72 列"
              aria-label="字符画"
            />
            <div class="art-presets">
              <el-button v-for="preset in ART_PRESETS" :key="preset.label" size="small" @click="draft.asciiArt = preset.art">
                {{ preset.label }}
              </el-button>
            </div>
          </div>
        </div>

        <div class="form-row form-row-top">
          <label class="form-label">使用提醒</label>
          <el-input
            v-model="draft.policyLines"
            type="textarea"
            :rows="7"
            resize="vertical"
            placeholder="每行一条使用规范或资源提醒"
            aria-label="使用提醒"
          />
        </div>

        <div class="form-row">
          <label class="form-label">节假日</label>
          <el-switch v-model="draft.showHoliday" aria-label="活动期间自动显示节假日区块" />
          <span class="muted">活动进行中时自动附带公开的名称、折扣与时间窗口</span>
        </div>

        <div class="form-row">
          <label class="form-label">跳过账号</label>
          <el-input v-model="draft.skipUsers" style="width: 320px" placeholder="alice" aria-label="跳过账号" />
          <span class="muted">多个账号用逗号或空格分隔，这些账号不显示集群横幅</span>
        </div>

        <div class="form-actions">
          <span class="muted">保存后约 1 分钟内同步到各节点</span>
          <el-button type="primary" :loading="savingContent" :disabled="!data || !dirty" @click="saveContent">
            保存设置
          </el-button>
        </div>
      </div>
    </el-card>

    <el-card>
      <template #header>
        <div class="card-head">
          <span class="card-title">终端预览<InfoTip :items="PREVIEW_RULES" :width="340" /></span>
          <span class="muted">{{ previewSkipText }}</span>
        </div>
      </template>
      <div class="terminal-window">
        <div class="terminal-bar">
          <span class="terminal-dots">
            <i class="dot dot-red" />
            <i class="dot dot-yellow" />
            <i class="dot dot-green" />
          </span>
          <span class="terminal-title">ssh {{ PREVIEW_HOST }}</span>
        </div>
        <div class="terminal" translate="no">
          <div v-for="(line, li) in previewLines" :key="li" class="terminal-line"><span v-for="(span, si) in line" :key="si" :style="spanStyle(span)">{{ span.text }}</span></div>
        </div>
      </div>
    </el-card>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref } from "vue";
import { ElMessage } from "element-plus";
import { ApiClient, type ActiveHolidayCampaign, type SshBannerSettings } from "../../../lib/api";
import { authState } from "../../../lib/authStore";
import { settingsState } from "../../../lib/settingsStore";
import { formatServerMinute } from "../../../lib/time";
import InfoTip from "../../../components/InfoTip.vue";

const platformName = computed(() => authState.platformName || "Bursar");

const MODE_RULES = [
  "启用后，节点登录时先显示集群横幅，再显示个人未读消息；关闭后只显示个人未读消息。",
  "节点 Agent 每 60 秒同步一次，登录时只读本地文件，不做磁盘统计，不拖慢登录。",
  "首次启用时会把通过 SSH_NOTICES_LEGACY_BANNER 配置的旧静态横幅改名为 .disabled-by-gpuops，避免重复显示；停用后自动恢复。",
];
const CONTENT_RULES = [
  "使用提醒每行一条，保存后自动按终端宽度折行；不要在提醒里写具体账号的余额或磁盘数字。",
  "配色主题、副标题与字符画只影响横幅外观；字符画最多 12 行、每行 72 列，保存时会自动清理颜色转义等控制字符。",
  "节假日区块只展示公开的活动名称、GPU/CPU 折扣与北京时间窗口，不包含自动审批等管理端规则。",
  "跳过名单里的账号不显示集群横幅，默认不跳过任何账号。",
];
const PREVIEW_RULES = [
  "预览按当前编辑中的内容与配色主题实时生成，与节点下发的彩色横幅保持一致。",
  "节假日区块只在总开关开启、活动进行中且勾选自动显示时出现。",
];

const DEFAULT_SUBTITLE = "集群使用规范与提醒";
const HOLIDAY_BADGE = "节假日特惠";
const HOLIDAY_FALLBACK_NAME = "节日活动";
const PREVIEW_HOST = "node-60001";
const INNER_WIDTH = 72;
const ART_MAX_LINES = 12;

const HOLIDAY_COLORS = {
  red: "#f87171",
  green: "#4ade80",
  gold: "#fbbf24",
  magenta: "#f472b6",
  cyan: "#22d3ee",
  white: "#f8fafc",
  orange: "#ff8700",
  dim: "#94a3b8",
};

type ThemeKey = "cyan" | "pink" | "festive" | "emerald" | "amber" | "violet";

type BannerTheme = {
  key: ThemeKey;
  label: string;
  border: string;
  title: string;
  policy: string;
  accent: string;
};

const THEMES: BannerTheme[] = [
  { key: "cyan", label: "赛博青蓝", border: "#22d3ee", title: "#f8fafc", policy: "#22d3ee", accent: "#a5f3fc" },
  { key: "pink", label: "经典粉金", border: "#f472b6", title: "#ff5faf", policy: "#ff5faf", accent: "#fbbf24" },
  { key: "festive", label: "节庆红金", border: "#f87171", title: "#fbbf24", policy: "#f8fafc", accent: "#fbbf24" },
  { key: "emerald", label: "极客翠绿", border: "#34d399", title: "#22d3ee", policy: "#34d399", accent: "#22d3ee" },
  { key: "amber", label: "暖阳琥珀", border: "#fbbf24", title: "#fff7ed", policy: "#fbbf24", accent: "#fff7ed" },
  { key: "violet", label: "星夜紫韵", border: "#c084fc", title: "#818cf8", policy: "#c084fc", accent: "#818cf8" },
];

const CLASSIC_ART = [
  "██████╗ ██╗   ██╗██████╗ ███████╗ █████╗ ██████╗",
  "██╔══██╗██║   ██║██╔══██╗██╔════╝██╔══██╗██╔══██╗",
  "██████╔╝██║   ██║██████╔╝███████╗███████║██████╔╝",
  "██╔══██╗██║   ██║██╔══██╗╚════██║██╔══██║██╔══██╗",
  "██████╔╝╚██████╔╝██║  ██║███████║██║  ██║██║  ██║",
  "╚═════╝  ╚═════╝ ╚═╝  ╚═╝╚══════╝╚═╝  ╚═╝╚═╝  ╚═╝",
].join("\n");

const SLANT_ART = [
  "  ____  _   _ ____  ____   _    ____",
  " | __ )| | | |  _ \\/ ___| / \\  |  _ \\",
  " |  _ \\| | | | |_) \\___ \\/ _ \\ | |_) |",
  " | |_) | |_| |  _ < ___) / ___ \\|  _ <",
  " |____/ \\___/|_| \\_\\____/_/   \\_\\_| \\_\\",
].join("\n");

const TREE_ART = [
  "         /\\",
  "        /  \\",
  "       / /\\ \\",
  "      / /  \\ \\",
  "     / / /\\ \\ \\",
  "    / / /  \\ \\ \\",
  "   / / /    \\ \\ \\",
  "  / /_/______\\ \\ \\",
  "       ||||||",
  "     Bursar",
].join("\n");

const LANTERN_ART = [
  "      .-\"\"\"\"-.          .-\"\"\"\"-.",
  "     /        \\        /        \\",
  "    |  .--.    |      |    .--.  |",
  "    |  |  |    |      |    |  |  |",
  "    |  '--'    |      |    '--'  |",
  "     \\        /        \\        /",
  "      '-....-'          '-....-'",
  "         ||                ||",
  "       Bursar        Bursar",
].join("\n");

const ART_PRESETS = [
  { label: "经典 Bursar（立体块字）", art: CLASSIC_ART },
  { label: "简约花体（Slant / Banner ASCII）", art: SLANT_ART },
  { label: "圣诞树 + Bursar", art: TREE_ART },
  { label: "节庆双灯笼 + Bursar", art: LANTERN_ART },
  { label: "清空（无字符画）", art: "" },
];

type PreviewSpan = {
  text: string;
  color?: string;
  background?: string;
  bold?: boolean;
  underline?: boolean;
  dim?: boolean;
  fullWidth?: boolean;
};

type PreviewLine = PreviewSpan[];

const data = ref<SshBannerSettings | null>(null);
const activeHoliday = ref<ActiveHolidayCampaign | null>(null);
const loading = ref(false);
const error = ref("");
const savingEnabled = ref(false);
const savingContent = ref(false);
const draft = reactive({
  title: "",
  subtitle: DEFAULT_SUBTITLE,
  theme: "cyan" as ThemeKey,
  asciiArt: CLASSIC_ART,
  policyLines: "",
  showHoliday: true,
  skipUsers: "",
});

function client() {
  return new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
}

function errorText(e: any): string {
  return e?.message ?? String(e);
}

function parseLines(text: string): string[] {
  return text
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
}

function parseSkipUsers(text: string): string[] {
  return text
    .split(/[\s,，]+/)
    .map((name) => name.trim())
    .filter(Boolean);
}

function normalizeThemeKey(theme: string | undefined): ThemeKey {
  const found = THEMES.find((item) => item.key === theme);
  return found ? found.key : "cyan";
}

function applyToDraft(settings: SshBannerSettings) {
  draft.title = settings.title;
  draft.subtitle = settings.subtitle || DEFAULT_SUBTITLE;
  draft.theme = normalizeThemeKey(settings.theme);
  draft.asciiArt = settings.ascii_art ?? "";
  draft.policyLines = settings.policy_lines.join("\n");
  draft.showHoliday = settings.show_holiday;
  draft.skipUsers = settings.skip_users.join(", ");
}

const dirty = computed(() => {
  if (!data.value) return false;
  return (
    draft.title !== data.value.title ||
    draft.subtitle !== (data.value.subtitle || DEFAULT_SUBTITLE) ||
    draft.theme !== normalizeThemeKey(data.value.theme) ||
    draft.asciiArt !== (data.value.ascii_art ?? "") ||
    draft.policyLines !== data.value.policy_lines.join("\n") ||
    draft.showHoliday !== data.value.show_holiday ||
    draft.skipUsers !== data.value.skip_users.join(", ")
  );
});

let requestSeq = 0;
async function load(): Promise<void> {
  const seq = ++requestSeq;
  loading.value = true;
  try {
    const [settings, holiday] = await Promise.all([
      client().getAdminSshBannerSettings(),
      client().userHolidayActive().catch(() => ({ active: false, campaign: null })),
    ]);
    if (seq !== requestSeq) return;
    data.value = settings;
    activeHoliday.value = holiday.campaign;
    applyToDraft(settings);
    error.value = "";
  } catch (e) {
    if (seq === requestSeq) error.value = errorText(e);
  } finally {
    if (seq === requestSeq) loading.value = false;
  }
}

async function setEnabled(on: boolean) {
  savingEnabled.value = true;
  try {
    data.value = await client().updateAdminSshBannerSettings({ enabled: on });
    error.value = "";
  } catch (e) {
    ElMessage.error(errorText(e));
  } finally {
    savingEnabled.value = false;
  }
}

async function saveContent() {
  if (!data.value) return;
  savingContent.value = true;
  try {
    const resp = await client().updateAdminSshBannerSettings({
      title: draft.title.trim(),
      theme: draft.theme,
      subtitle: draft.subtitle.trim(),
      ascii_art: draft.asciiArt,
      policy_lines: parseLines(draft.policyLines),
      show_holiday: draft.showHoliday,
      skip_users: parseSkipUsers(draft.skipUsers),
    });
    data.value = resp;
    applyToDraft(resp);
    error.value = "";
    ElMessage.success("横幅设置已保存");
  } catch (e) {
    ElMessage.error(errorText(e));
  } finally {
    savingContent.value = false;
  }
}

function charWidth(ch: string): number {
  const code = ch.codePointAt(0) ?? 0;
  if (code < 0x300) return 1;
  if (
    (code >= 0x1100 && code <= 0x115f) ||
    (code >= 0x2600 && code <= 0x27bf) ||
    (code >= 0x2e80 && code <= 0xa4cf) ||
    (code >= 0xac00 && code <= 0xd7a3) ||
    (code >= 0xf900 && code <= 0xfaff) ||
    (code >= 0xfe30 && code <= 0xfe6f) ||
    (code >= 0xff00 && code <= 0xff60) ||
    (code >= 0xffe0 && code <= 0xffe6) ||
    (code >= 0x1f000 && code <= 0x1faff) ||
    (code >= 0x20000 && code <= 0x3fffd)
  ) {
    return 2;
  }
  return 1;
}

function displayWidth(text: string): number {
  let width = 0;
  for (const ch of text) width += charWidth(ch);
  return width;
}

function wrapLine(text: string, width: number): string[] {
  const lines: string[] = [];
  let rest = text;
  while (rest) {
    let used = 0;
    let cut = 0;
    let lastBreak = -1;
    let prev = "";
    for (let i = 0; i < rest.length; ) {
      const ch = String.fromCodePoint(rest.codePointAt(i) ?? 0);
      if (i > 0 && (prev === " " || ch === " " || charWidth(prev) === 2 || charWidth(ch) === 2)) lastBreak = i;
      used += charWidth(ch);
      if (used > width) {
        cut = lastBreak > 0 ? lastBreak : i;
        break;
      }
      prev = ch;
      i += ch.length;
      cut = i;
    }
    if (cut <= 0) cut = rest.length;
    lines.push(rest.slice(0, cut).trimEnd());
    rest = rest.slice(cut).trimStart();
  }
  return lines.length ? lines : [""];
}

const ANSI_SEQUENCE = /\x1b\[[0-?]*[ -/]*[@-~]/g;

function sanitizeSingleLine(text: string): string {
  return text
    .replace(ANSI_SEQUENCE, "")
    .replace(/[\u0000-\u001f\u007f]/g, " ")
    .replace(/\s+/g, " ")
    .trim();
}

function clipLine(text: string, width: number): string {
  let used = 0;
  let out = "";
  for (const ch of text) {
    const w = charWidth(ch);
    if (used + w > width) break;
    out += ch;
    used += w;
  }
  return out.replace(/\s+$/u, "");
}

function sanitizeArt(raw: string): string[] {
  const cleaned = raw.replace(ANSI_SEQUENCE, "").replace(/\r\n?/g, "\n");
  const lines = cleaned
    .split("\n")
    .map((line) => clipLine(line.replace(/[\u0000-\u0008\u000b-\u001f\u007f]/g, ""), INNER_WIDTH));
  while (lines.length && !lines[0]) lines.shift();
  while (lines.length && !lines[lines.length - 1]) lines.pop();
  return lines.slice(0, ART_MAX_LINES);
}

function holidayDiscountPhrase(rate: number): string {
  if (rate <= 0) return "免费";
  const tenths = Math.round(rate * 1000) / 100;
  return `${tenths} 折优惠 (${rate}x)`;
}

function holidayArt(effect: string): PreviewLine[] {
  const { red, green, gold, magenta, cyan, white, orange } = HOLIDAY_COLORS;
  switch (effect) {
    case "snow":
      return [
        [{ text: "      *      ", color: green }],
        [{ text: "     ***     ", color: green }],
        [{ text: "    *****    ", color: green }],
        [{ text: "   *******   ", color: green }],
        [{ text: "     |||     ", color: gold }],
      ];
    case "lantern_fireworks":
      return [
        [{ text: "     ===     ", color: gold }],
        [{ text: "   (#####)   ", color: red }],
        [{ text: "   (#####)   ", color: red }],
        [{ text: "     ===     ", color: gold }],
        [{ text: "    / | \\    ", color: gold }],
      ];
    case "confetti":
      return [
        [{ text: "   ", color: gold }, { text: "\\", color: gold }, { text: "  |  ", color: cyan }, { text: "/", color: magenta }, { text: "   " }],
        [{ text: "  " }, { text: "--", color: gold }, { text: "  " }, { text: "*", color: cyan }, { text: "  " }, { text: "--", color: magenta }, { text: "  " }],
        [{ text: "   " }, { text: "/", color: magenta }, { text: "  |  ", color: cyan }, { text: "\\", color: gold }, { text: "   " }],
        [{ text: "  " }, { text: ".", color: cyan }, { text: "  " }, { text: "*", color: gold }, { text: " " }, { text: "*", color: magenta }, { text: "  " }, { text: ".", color: cyan }, { text: "  " }],
        [{ text: "   " }, { text: "*", color: gold }, { text: "  " }, { text: ".", color: cyan }, { text: "  " }, { text: "*", color: magenta }, { text: "   " }],
      ];
    case "petals":
      return [
        [{ text: "      " }, { text: ".", color: white }, { text: "      " }],
        [{ text: "    " }, { text: "\\", color: white }, { text: " " }, { text: "|", color: magenta }, { text: " " }, { text: "/", color: white }, { text: "    " }],
        [{ text: "  " }, { text: "--", color: magenta }, { text: " " }, { text: "(*)", color: white }, { text: " " }, { text: "--", color: magenta }, { text: "  " }],
        [{ text: "    " }, { text: "/", color: white }, { text: " " }, { text: "|", color: magenta }, { text: " " }, { text: "\\", color: white }, { text: "    " }],
        [{ text: "      " }, { text: "'", color: white }, { text: "      " }],
      ];
    case "matrix":
      return [
        [{ text: "  </>   01   ", color: green }],
        [{ text: "  01    10   ", color: green }],
        [{ text: "  </>  { }   ", color: green }],
        [{ text: "  10    01   ", color: green }],
        [{ text: "    </> 01   ", color: green }],
      ];
    case "halloween":
      return [
        [{ text: "      _      ", color: green }],
        [{ text: '    .-"-.    ', color: orange }],
        [{ text: "   / ", color: orange }, { text: "o", color: gold }, { text: " ", color: orange }, { text: "o", color: gold }, { text: " \\   ", color: orange }],
        [{ text: "  |   ", color: orange }, { text: "^", color: gold }, { text: "   |  ", color: orange }],
        [{ text: "   \\ ___ /   ", color: orange }],
      ];
    case "moonlight":
      return [
        [{ text: "   " }, { text: "*", color: cyan }, { text: "  " }, { text: ".--.", color: gold }, { text: "   " }],
        [{ text: "     " }, { text: "/   )", color: gold }, { text: "  " }, { text: "*", color: cyan }],
        [{ text: "  " }, { text: "*", color: cyan }, { text: " " }, { text: "|   (", color: gold }, { text: "    " }],
        [{ text: "     " }, { text: "\\   )", color: gold }, { text: "   " }],
        [{ text: "   " }, { text: "*", color: cyan }, { text: "  " }, { text: "'--'", color: gold }, { text: " " }, { text: "*", color: cyan }, { text: " " }],
      ];
    default:
      return [
        [{ text: "  " }, { text: "*", color: gold }, { text: "   " }, { text: ".", color: cyan }, { text: "   " }, { text: "*", color: gold }, { text: "  " }],
        [{ text: "    " }, { text: ".", color: cyan }, { text: "  " }, { text: "*", color: gold }, { text: "  " }, { text: ".", color: cyan }, { text: "  " }],
        [{ text: "  " }, { text: "*", color: gold }, { text: "   " }, { text: ".", color: cyan }, { text: "   " }, { text: "*", color: gold }, { text: "  " }],
        [{ text: "    " }, { text: ".", color: cyan }, { text: "  " }, { text: "*", color: gold }, { text: "  " }, { text: ".", color: cyan }, { text: "  " }],
        [{ text: "  " }, { text: "*", color: gold }, { text: "   " }, { text: ".", color: cyan }, { text: "   " }, { text: "*", color: gold }, { text: "  " }],
      ];
  }
}

const DEFAULT_BURSAR_WORDMARK = [
  "██████╗ ██╗   ██╗██████╗ ███████╗ █████╗ ██████╗",
  "██╔══██╗██║   ██║██╔══██╗██╔════╝██╔══██╗██╔══██╗",
  "██████╔╝██║   ██║██████╔╝███████╗███████║██████╔╝",
  "██╔══██╗██║   ██║██╔══██╗╚════██║██╔══██║██╔══██╗",
  "██████╔╝╚██████╔╝██║  ██║███████║██║  ██║██║  ██║",
  "╚═════╝  ╚═════╝ ╚═╝  ╚═╝╚══════╝╚═╝  ╚═╝╚═╝  ╚═╝",
];

function holidayLogoLines(effect: string | undefined, titleColor: string): PreviewLine[] {
  const emblem = holidayArt(effect || "");
  const rows = Math.max(emblem.length, DEFAULT_BURSAR_WORDMARK.length);
  const lines: PreviewLine[] = [];
  for (let i = 0; i < rows; i += 1) {
    const row: PreviewLine = i < emblem.length ? [...emblem[i]] : [{ text: " ".repeat(13) }];
    if (i < DEFAULT_BURSAR_WORDMARK.length) {
      row.push({ text: "   " }, { text: DEFAULT_BURSAR_WORDMARK[i], color: titleColor, bold: true });
    }
    lines.push(row);
  }
  return lines;
}

function holidayBlockLines(holiday: ActiveHolidayCampaign): PreviewLine[] {
  const { gold, white, dim } = HOLIDAY_COLORS;
  const holidayName = sanitizeSingleLine(holiday.name) || HOLIDAY_FALLBACK_NAME;
  const lines: PreviewLine[] = [];
  const head: PreviewLine = [
    { text: ` ${HOLIDAY_BADGE} `, color: "#ffffff", background: "#dc2626", bold: true },
    { text: " " },
    { text: holidayName, color: gold, bold: true },
  ];
  if (holiday.discount_enabled && holiday.discount_rate < 1) {
    const badge = holiday.discount_rate <= 0 ? "算力免费" : holiday.discount_rate === 0.5 ? "算力半价" : "算力优惠";
    const phrase = holidayDiscountPhrase(holiday.discount_rate);
    const combined: PreviewLine = [
      ...head,
      { text: "  " },
      { text: ` ${badge} `, color: "#000000", background: "#4ade80", bold: true },
      { text: " " },
      { text: `GPU/CPU ${phrase}`, color: gold, bold: true },
    ];
    const combinedWidth = combined.reduce((sum, s) => sum + displayWidth(s.text), 0);
    if (combinedWidth <= INNER_WIDTH) {
      lines.push(combined);
    } else {
      lines.push(head, [
        { text: ` ${badge} `, color: "#000000", background: "#4ade80", bold: true },
        { text: " " },
        { text: "GPU + CPU 积分消耗享 " },
        { text: phrase, color: gold, bold: true },
      ]);
    }
  } else {
    lines.push(head);
  }
  const from = formatServerMinute(holiday.start_at);
  const to = formatServerMinute(holiday.end_at);
  lines.push([{ text: `活动时段: ${from} ~ ${to} (UTC+8)`, color: dim }]);
  lines.push([{ text: "祝节日快乐、实验顺利、Loss 稳步收敛、早日 Accept!", color: white, bold: true }]);
  return lines;
}

const currentTheme = computed(() => THEMES.find((item) => item.key === draft.theme) ?? THEMES[0]);

const previewSkipText = computed(() => {
  const skipped = parseSkipUsers(draft.skipUsers).join(", ");
  return skipped ? `跳过账号：${skipped}` : "没有跳过账号";
});

const previewLines = computed<PreviewLine[]>(() => {
  const theme = currentTheme.value;
  const border = theme.border;
  const title = sanitizeSingleLine(draft.title) || platformName.value;
  const subtitle = sanitizeSingleLine(draft.subtitle) || DEFAULT_SUBTITLE;
  const holiday = draft.showHoliday ? activeHoliday.value : null;
  const inner: PreviewLine[] = [];

  if (holiday) {
    for (const line of holidayLogoLines(holiday.atmosphere_effect, theme.title)) inner.push(line);
    inner.push([{ text: " " }]);
  } else {
    const art = sanitizeArt(draft.asciiArt);
    if (art.length) {
      for (const line of art) inner.push([{ text: line, color: theme.title, bold: true }]);
      inner.push([{ text: " " }]);
    }
  }

  for (const line of wrapLine(`${title} | ${subtitle}`, INNER_WIDTH)) {
    inner.push([{ text: line, color: theme.title, bold: true }]);
  }

  const policy = parseLines(draft.policyLines).map(sanitizeSingleLine).filter(Boolean);
  if (policy.length) {
    inner.push([{ text: " " }]);
    for (const line of policy) {
      for (const wrapped of wrapLine(line, INNER_WIDTH)) inner.push([{ text: wrapped, color: theme.policy }]);
    }
  }

  if (holiday) {
    inner.push([{ text: " " }]);
    for (const line of holidayBlockLines(holiday)) inner.push(line);
  }

  const origin = typeof window !== "undefined" ? window.location.origin : "";
  const portalLabel = "平台入口: ";
  const portalURL = `${origin}/user/notifications`;
  inner.push([{ text: " " }]);
  const portalLines = wrapLine(portalLabel + portalURL, INNER_WIDTH);
  if (portalLines.length === 1) {
    inner.push([{ text: portalLabel, color: theme.policy }, { text: portalURL, color: "#67e8f9", underline: true }]);
  } else {
    for (const line of portalLines) inner.push([{ text: line, color: theme.policy }]);
  }

  const rule = (left: string, right: string): PreviewLine => [
    { text: left + "━".repeat(INNER_WIDTH + 2) + right, color: border },
  ];
  const out: PreviewLine[] = [rule("┏", "┓")];
  for (const spans of inner) {
    if (spans.length === 1 && spans[0].fullWidth) {
      out.push(spans);
      continue;
    }
    const width = spans.reduce((sum, span) => sum + displayWidth(span.text), 0);
    const pad = Math.max(0, INNER_WIDTH - width);
    const line: PreviewLine = [{ text: "┃", color: border }, { text: " " }];
    for (const span of spans) line.push(span);
    if (pad > 0) line.push({ text: " ".repeat(pad) });
    line.push({ text: " " }, { text: "┃", color: border });
    out.push(line);
  }
  out.push(rule("┗", "┛"));
  out.push([{ text: "主机 node-60001 | 用户 alice | 2026-12-21 20:00", dim: true }]);
  return out;
});

function spanStyle(span: PreviewSpan): Record<string, string> {
  const style: Record<string, string> = {};
  if (span.color) style.color = span.color;
  if (span.background) style.background = span.background;
  if (span.bold) style.fontWeight = "700";
  if (span.underline) style.textDecoration = "underline";
  if (span.dim) style.opacity = "0.55";
  return style;
}

onMounted(() => {
  void load();
});

defineExpose({ load, loading });
</script>

<style scoped>
.ssh-banner-panel { display: flex; flex-direction: column; gap: 14px; min-width: 0; }
.mode-card :deep(.el-card__body) { padding: 16px 18px; }
.mode-row { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 12px; }
.mode-name { display: inline-flex; align-items: center; color: #0f172a; font-size: 15px; font-weight: 700; }
.mode-hint { color: #64748b; font-size: 13px; }
.card-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
.card-title { display: inline-flex; align-items: center; color: #0f172a; font-size: 14px; font-weight: 700; }
.form-grid { display: flex; flex-direction: column; gap: 16px; }
.form-row { display: flex; align-items: center; flex-wrap: wrap; gap: 10px 14px; }
.form-row-top { align-items: flex-start; }
.form-label { width: 72px; flex: 0 0 auto; color: #334155; font-size: 13px; font-weight: 650; }
.form-actions { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.muted { color: #64748b; font-size: 12.5px; }
.theme-grid { display: flex; flex-wrap: wrap; gap: 8px; }
.theme-chip {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  padding: 6px 10px;
  border: 1px solid #cbd5e1;
  border-radius: 8px;
  background: #fff;
  color: #334155;
  cursor: pointer;
  font-size: 13px;
  transition: border-color 0.15s, box-shadow 0.15s;
}
.theme-chip:hover { border-color: #94a3b8; }
.theme-chip.active { border-color: #2563eb; box-shadow: 0 0 0 2px rgba(37, 99, 235, 0.18); color: #0f172a; font-weight: 650; }
.theme-swatch {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 26px;
  height: 22px;
  border-radius: 5px;
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, "Liberation Mono", monospace;
  font-size: 12px;
  font-weight: 700;
}
.theme-name { white-space: nowrap; }
.art-editor { display: flex; flex-direction: column; gap: 8px; flex: 1 1 420px; min-width: 0; max-width: 640px; }
.art-input :deep(textarea) {
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, "Liberation Mono", monospace;
  font-size: 12.5px;
  line-height: 1.45;
}
.art-presets { display: flex; flex-wrap: wrap; gap: 6px; }
.terminal-window {
  border-radius: 10px;
  overflow: hidden;
  background: #0b1220;
  box-shadow: 0 10px 28px rgba(15, 23, 42, 0.28);
}
.terminal-bar {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 8px 12px;
  background: #1e293b;
  border-bottom: 1px solid #334155;
}
.terminal-dots { display: inline-flex; gap: 6px; }
.dot { display: inline-block; width: 11px; height: 11px; border-radius: 50%; }
.dot-red { background: #ff5f57; }
.dot-yellow { background: #febc2e; }
.dot-green { background: #28c840; }
.terminal-title {
  color: #94a3b8;
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, "Liberation Mono", monospace;
  font-size: 12px;
}
.terminal {
  padding: 14px 16px;
  color: #e2e8f0;
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, "Liberation Mono", monospace;
  font-size: 12.5px;
  line-height: 1.55;
  overflow-x: auto;
}
.terminal-line { white-space: pre; min-height: 1.55em; }
@media (max-width: 640px) {
  .form-label { width: auto; }
  .form-row :deep(.el-input) { width: 100% !important; }
}
</style>
