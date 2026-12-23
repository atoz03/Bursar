<template>
  <div class="annual-review-page" :class="{ 'is-reduced': reducedMotion, 'is-preview': previewMode }">
    <div class="ar-topbar">
      <el-button text class="ar-back" @click="goBack">
        <el-icon><ArrowLeft /></el-icon>
        <span>{{ previewMode ? "返回年度回顾设置" : "返回我的积分" }}</span>
      </el-button>
      <el-tag v-if="previewMode" type="warning" effect="light" round>管理员预览</el-tag>
    </div>

    <div v-if="loading" class="ar-state">
      <div class="ar-loader-ring" />
      <p>正在整理这一年的算力足迹…</p>
    </div>

    <div v-else-if="error" class="ar-state">
      <el-icon :size="32"><WarningFilled /></el-icon>
      <p class="ar-state-title">{{ error }}</p>
      <el-button type="primary" plain @click="goBack">{{ previewMode ? "返回年度回顾设置" : "返回我的积分" }}</el-button>
    </div>

    <div v-else-if="report" class="ar-shell">
      <article
        ref="cardRef"
        class="ar-card"
        :class="[`ar-theme-${activeKey}`, { 'is-dir-back': slideDir < 0 }]"
        :style="cardPointerStyle"
        @mousemove="onCardMouseMove"
        @mouseleave="onCardMouseLeave"
        @touchstart.passive="onTouchStart"
        @touchend.passive="onTouchEnd"
      >
        <!-- 动态极光与星尘画布背景 -->
        <div class="ar-bg" aria-hidden="true">
          <span class="ar-orb ar-orb-1" />
          <span class="ar-orb ar-orb-2" />
          <span class="ar-orb ar-orb-3" />
          <span class="ar-grid-mesh" />
          <span class="ar-spotlight" />
          <canvas ref="bgCanvasRef" class="ar-particles" />
        </div>

        <!-- 顶部故事分段进度条 -->
        <div class="ar-story-progress" role="tablist" aria-label="回顾页面">
          <button
            v-for="(slide, i) in slides"
            :key="slide.key"
            type="button"
            role="tab"
            class="ar-seg"
            :class="{ done: i < current, active: i === current }"
            :aria-label="slide.label"
            :aria-selected="i === current"
            @click="goTo(i)"
          >
            <i class="ar-seg-fill" />
          </button>
        </div>

        <Transition :name="slideDir >= 0 ? 'ar-slide-next' : 'ar-slide-prev'" mode="out-in">
          <section :key="activeKey" class="ar-slide">
            <!-- 1. 封面 -->
            <template v-if="activeKey === 'cover'">
              <div class="ar-cover">
                <div class="ar-year-watermark" aria-hidden="true">{{ report.year }}</div>
                <div class="ar-orbital-badge ar-enter" style="--d: 0ms">
                  <span class="ar-orbital-ring" />
                  <span class="ar-kicker">{{ `${report.year} 年度回顾` }}</span>
                </div>
                <h1 class="ar-cover-name ar-enter" style="--d: 110ms">{{ displayName }}</h1>
                <p v-if="report.data_from" class="ar-cover-range ar-enter" style="--d: 190ms">
                  {{ `数据区间 ${report.data_from} 至 ${report.data_to}` }}
                </p>
                <p v-if="report.greeting" class="ar-greeting ar-enter" style="--d: 260ms">{{ report.greeting }}</p>
                <p class="ar-cover-hint ar-enter" style="--d: 320ms">
                  {{ hasUsage ? "点击下一步，看看这一年的算力足迹" : "今年还没有用量记录，先看看你的年度身份" }}
                </p>
                <div class="ar-cover-cta ar-enter" style="--d: 390ms">
                  <button type="button" class="ar-hero-btn" @click="next">
                    <span>开始回顾</span>
                    <el-icon><ArrowRight /></el-icon>
                  </button>
                </div>
              </div>
            </template>

            <!-- 2. 用量总览 -->
            <template v-else-if="activeKey === 'overview'">
              <span class="ar-step ar-enter" style="--d: 0ms">用量总览</span>
              <h2 class="ar-slide-title ar-enter" style="--d: 70ms">{{ `${report.year} 年，你在平台上留下了这些` }}</h2>
              <div class="ar-stat-grid">
                <div class="ar-stat ar-accent-cyan ar-enter" style="--d: 130ms">
                  <span>GPU 时长</span>
                  <strong>{{ fmtNumber(anim.gpuHours, 1) }}<em>小时</em></strong>
                </div>
                <div class="ar-stat ar-accent-indigo ar-enter" style="--d: 190ms">
                  <span>CPU 时长</span>
                  <strong>{{ fmtNumber(anim.cpuHours, 1) }}<em>小时</em></strong>
                </div>
                <div class="ar-stat ar-accent-emerald ar-enter" style="--d: 250ms">
                  <span>活跃天数</span>
                  <strong>{{ Math.round(anim.activeDays) }}<em>天</em></strong>
                </div>
                <div class="ar-stat ar-accent-amber ar-enter" style="--d: 310ms">
                  <span>消耗积分</span>
                  <strong>{{ fmtNumber(anim.pointsSpent, 2) }}<em>积分</em></strong>
                </div>
                <div class="ar-stat ar-accent-rose ar-enter" style="--d: 370ms">
                  <span>获得积分</span>
                  <strong>{{ fmtNumber(anim.pointsCredited, 2) }}<em>积分</em></strong>
                </div>
                <div class="ar-stat ar-accent-sky ar-enter" style="--d: 430ms">
                  <span>首次活跃</span>
                  <strong class="is-date">{{ report.first_active_date || "-" }}</strong>
                </div>
              </div>
              <div v-if="hasUsage && computeTotalHours > 0" class="ar-ratio-card ar-enter" style="--d: 460ms">
                <div class="ar-ratio-head">
                  <span><i class="ar-swatch is-gpu" />GPU {{ `${gpuSharePct}%` }}</span>
                  <span><i class="ar-swatch is-cpu" />CPU {{ `${cpuSharePct}%` }}</span>
                </div>
                <div class="ar-ratio-track">
                  <div class="ar-ratio-gpu" :style="{ width: `${gpuSharePct}%` }" />
                  <div class="ar-ratio-cpu" :style="{ width: `${cpuSharePct}%` }" />
                </div>
              </div>
              <p v-if="!hasUsage" class="ar-empty-note ar-enter" style="--d: 480ms">这一年还没有算力用量记录，明年一起把炉火烧旺。</p>
              <p v-else-if="report.data_from" class="ar-note ar-enter" style="--d: 480ms">{{ `平台数据区间：${report.data_from} 至 ${report.data_to}` }}</p>
            </template>

            <!-- 3. 高光时刻 -->
            <template v-else-if="activeKey === 'peak'">
              <span class="ar-step ar-enter" style="--d: 0ms">高光时刻</span>
              <h2 class="ar-slide-title ar-enter" style="--d: 70ms">最拼的一天与最爱的硬件</h2>
              <div class="ar-peak-grid">
                <div class="ar-peak-card ar-accent-amber ar-enter" style="--d: 140ms">
                  <span>最忙一天</span>
                  <template v-if="report.busiest_day">
                    <strong>{{ report.busiest_day.date }}</strong>
                    <small>{{ `${fmtHours(report.busiest_day.gpu_hours)} GPU · ${fmtPoints(report.busiest_day.points_spent)}` }}</small>
                  </template>
                  <strong v-else>暂无</strong>
                </div>
                <div class="ar-peak-card ar-accent-emerald ar-enter" style="--d: 220ms">
                  <span>最长连续</span>
                  <strong>{{ `${Math.round(anim.streakDays)} 天` }}</strong>
                  <small>连续活跃的坚持</small>
                </div>
                <div class="ar-peak-card ar-accent-cyan ar-enter" style="--d: 300ms">
                  <span>常用节点</span>
                  <strong>{{ report.top_node_id || "暂无" }}</strong>
                  <small>{{ `共使用 ${report.nodes_used_count} 个节点` }}</small>
                </div>
                <div class="ar-peak-card ar-accent-violet ar-enter" style="--d: 380ms">
                  <span>最爱 GPU</span>
                  <strong>{{ report.top_gpu_model || "暂无记录" }}</strong>
                  <small>按实际用卡时长统计</small>
                </div>
              </div>
            </template>

            <!-- 4. 作息人设 -->
            <template v-else-if="activeKey === 'schedule'">
              <span class="ar-step ar-enter" style="--d: 0ms">作息人设</span>
              <div class="ar-persona ar-enter" style="--d: 80ms">
                <div class="ar-persona-title">{{ report.persona.title }}</div>
                <div class="ar-persona-sub">{{ report.persona.subtitle }}</div>
              </div>
              <template v-if="report.hourly_from">
                <div class="ar-chart ar-enter" style="--d: 160ms" role="img" :aria-label="hourlyAria">
                  <div v-for="hour in 24" :key="hour" class="ar-bar-wrap" :title="barTitle(hour - 1)">
                    <div
                      class="ar-bar"
                      :class="[barClass(hour - 1), { 'is-ready': chartReady }]"
                      :style="{ height: barHeight(hour - 1), '--bd': `${(hour - 1) * 26}ms` }"
                    />
                  </div>
                </div>
                <div class="ar-chart-axis ar-enter" style="--d: 220ms">
                  <span v-for="tick in CHART_TICKS" :key="tick">{{ hourLabel(tick) }}</span>
                </div>
                <div class="ar-schedule-grid">
                  <div class="ar-mini ar-accent-amber ar-enter" style="--d: 280ms">
                    <span>高峰时段</span>
                    <strong>{{ report.peak_hour !== null ? hourLabel(report.peak_hour) : "-" }}</strong>
                  </div>
                  <div class="ar-mini ar-accent-violet ar-enter" style="--d: 340ms">
                    <span>深夜占比</span>
                    <strong>{{ `${fmtNumber(anim.lateNightPct, 1)}%` }}</strong>
                  </div>
                  <div class="ar-mini ar-accent-cyan ar-enter" style="--d: 400ms">
                    <span>最晚活跃</span>
                    <strong>{{ formatLatest(report.latest_active_at) }}</strong>
                  </div>
                </div>
                <p class="ar-note ar-enter" style="--d: 460ms">{{ `作息来自最近保留期内的逐分钟记录，样本起点 ${report.hourly_from}` }}</p>
              </template>
              <p v-else class="ar-empty-note ar-enter" style="--d: 200ms">逐分钟样本不足，暂不判断作息。</p>
            </template>

            <!-- 5. 年度总结 -->
            <template v-else>
              <span class="ar-step ar-enter" style="--d: 0ms">年度总结</span>
              <h2 class="ar-slide-title ar-enter" style="--d: 70ms">{{ `${report.year} 年度关键词` }}</h2>
              <div v-if="report.gpu_hours_percentile > 0" class="ar-percentile ar-enter" style="--d: 140ms">
                <div class="ar-percentile-glow" />
                <strong>{{ `${fmtNumber(anim.percentile, 1)}%` }}</strong>
                <span>的活跃用户 GPU 时长不超过你</span>
              </div>
              <div class="ar-summary-list">
                <div class="ar-summary-item ar-accent-amber ar-enter" style="--d: 210ms">
                  <span>年度身份</span>
                  <strong>{{ report.persona.title }}</strong>
                </div>
                <div class="ar-summary-item ar-accent-cyan ar-enter" style="--d: 270ms">
                  <span>GPU 总时长</span>
                  <strong>{{ fmtHours(anim.gpuHours) }}</strong>
                </div>
                <div class="ar-summary-item ar-accent-emerald ar-enter" style="--d: 330ms">
                  <span>最长连续</span>
                  <strong>{{ `${Math.round(anim.streakDays)} 天` }}</strong>
                </div>
                <div class="ar-summary-item ar-accent-violet ar-enter" style="--d: 390ms">
                  <span>最爱硬件</span>
                  <strong>{{ report.top_gpu_model || report.top_node_id || "暂无" }}</strong>
                </div>
              </div>
              <p v-if="report.greeting" class="ar-greeting ar-greeting-bottom ar-enter" style="--d: 450ms">{{ report.greeting }}</p>
              <div class="ar-actions ar-enter" style="--d: 510ms">
                <button type="button" class="ar-hero-btn" :disabled="exporting" @click="exportCard">
                  <el-icon :class="{ 'is-loading': exporting }"><Download /></el-icon>
                  <span>保存纪念卡片</span>
                </button>
                <button type="button" class="ar-ghost-btn" @click="restart">再看一遍</button>
              </div>
              <p class="ar-note ar-export-note ar-enter" style="--d: 560ms">纪念卡片在你的浏览器本地生成，不会上传到服务器。</p>
            </template>
          </section>
        </Transition>
      </article>

      <div class="ar-controls">
        <el-button round :disabled="current === 0" @click="prev">
          <el-icon><ArrowLeft /></el-icon>
          <span>上一页</span>
        </el-button>
        <div class="ar-dots" role="tablist" aria-label="回顾页面">
          <button
            v-for="(slide, i) in slides"
            :key="slide.key"
            type="button"
            role="tab"
            class="ar-dot"
            :class="{ active: i === current }"
            :aria-label="slide.label"
            :aria-selected="i === current"
            @click="goTo(i)"
          />
        </div>
        <el-button type="primary" round :disabled="current >= slides.length - 1" @click="next">
          <span>下一页</span>
          <el-icon><ArrowRight /></el-icon>
        </el-button>
      </div>
      <div class="ar-foot">
        <span>{{ `${current + 1} / ${slides.length}` }}</span>
        <span class="ar-keyboard-hint">← → 切换页面</span>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { ElMessage } from "element-plus";
import { ArrowLeft, ArrowRight, Download, WarningFilled } from "@element-plus/icons-vue";
import { ApiClient, type AnnualReviewReport } from "../../lib/api";
import { authState } from "../../lib/authStore";
import { settingsState } from "../../lib/settingsStore";
import { downloadAnnualReviewCard } from "../../lib/annualReviewCard";
import { formatServerMinute } from "../../lib/time";

type SlideKey = "cover" | "overview" | "peak" | "schedule" | "closing";

const CHART_TICKS = [0, 6, 12, 18, 23];

const route = useRoute();
const router = useRouter();

const loading = ref(true);
const error = ref("");
const report = ref<AnnualReviewReport | null>(null);
const current = ref(0);
const slideDir = ref(1);
const exporting = ref(false);
const reducedMotion = ref(false);
const chartReady = ref(false);

const cardRef = ref<HTMLElement | null>(null);
const bgCanvasRef = ref<HTMLCanvasElement | null>(null);
const pointer = reactive({ x: 50, y: 20, active: false });

const cardPointerStyle = computed(() => ({
  "--mx": `${pointer.x}%`,
  "--my": `${pointer.y}%`,
  "--spot-op": pointer.active ? "1" : "0",
}));

function onCardMouseMove(event: MouseEvent) {
  if (reducedMotion.value || !cardRef.value) return;
  const rect = cardRef.value.getBoundingClientRect();
  if (!rect.width || !rect.height) return;
  pointer.x = Math.max(0, Math.min(100, ((event.clientX - rect.left) / rect.width) * 100));
  pointer.y = Math.max(0, Math.min(100, ((event.clientY - rect.top) / rect.height) * 100));
  pointer.active = true;
}

function onCardMouseLeave() {
  pointer.active = false;
}

// 动态计数状态
const anim = reactive({
  gpuHours: 0,
  cpuHours: 0,
  activeDays: 0,
  pointsSpent: 0,
  pointsCredited: 0,
  streakDays: 0,
  lateNightPct: 0,
  percentile: 0,
});

let countRaf = 0;

function runCountUp() {
  window.cancelAnimationFrame(countRaf);
  const r = report.value;
  if (!r) return;
  const targets = {
    gpuHours: r.total_gpu_hours || 0,
    cpuHours: r.total_cpu_hours || 0,
    activeDays: r.active_days || 0,
    pointsSpent: r.total_points_spent || 0,
    pointsCredited: r.total_points_credited || 0,
    streakDays: r.longest_streak_days || 0,
    lateNightPct: (r.late_night_ratio || 0) * 100,
    percentile: r.gpu_hours_percentile || 0,
  };
  if (reducedMotion.value) {
    Object.assign(anim, targets);
    chartReady.value = true;
    return;
  }
  const duration = 900;
  const start = performance.now();
  chartReady.value = false;
  const step = (now: number) => {
    const t = Math.min(1, (now - start) / duration);
    const ease = 1 - Math.pow(1 - t, 3);
    anim.gpuHours = targets.gpuHours * ease;
    anim.cpuHours = targets.cpuHours * ease;
    anim.activeDays = targets.activeDays * ease;
    anim.pointsSpent = targets.pointsSpent * ease;
    anim.pointsCredited = targets.pointsCredited * ease;
    anim.streakDays = targets.streakDays * ease;
    anim.lateNightPct = targets.lateNightPct * ease;
    anim.percentile = targets.percentile * ease;
    if (t < 1) {
      countRaf = window.requestAnimationFrame(step);
    } else {
      Object.assign(anim, targets);
    }
  };
  countRaf = window.requestAnimationFrame(step);
  window.setTimeout(() => {
    chartReady.value = true;
  }, 160);
}

// 轻量星尘 + 烟花粒子画布
interface Star {
  x: number;
  y: number;
  vx: number;
  vy: number;
  r: number;
  alpha: number;
  phase: number;
  hue: string;
}
interface Spark {
  x: number;
  y: number;
  vx: number;
  vy: number;
  life: number;
  maxLife: number;
  r: number;
  color: string;
}

let particleRaf = 0;
let particleObs: ResizeObserver | null = null;
let stars: Star[] = [];
let sparks: Spark[] = [];
let canvasW = 0;
let canvasH = 0;

function spawnBurst() {
  if (reducedMotion.value || !canvasW || !canvasH) return;
  const palette = ["#38bdf8", "#fbbf24", "#f472b6", "#34d399", "#a78bfa", "#fde68a"];
  const origins = [
    { x: canvasW * 0.25, y: canvasH * 0.3 },
    { x: canvasW * 0.75, y: canvasH * 0.28 },
    { x: canvasW * 0.5, y: canvasH * 0.22 },
  ];
  for (const origin of origins) {
    for (let i = 0; i < 18; i++) {
      const angle = (Math.PI * 2 * i) / 18 + Math.random() * 0.25;
      const speed = 1.6 + Math.random() * 3.4;
      sparks.push({
        x: origin.x,
        y: origin.y,
        vx: Math.cos(angle) * speed,
        vy: Math.sin(angle) * speed - 0.8,
        life: 0,
        maxLife: 45 + Math.random() * 35,
        r: 1.6 + Math.random() * 2.2,
        color: palette[i % palette.length] ?? "#fde68a",
      });
    }
  }
}

function initParticles() {
  const canvas = bgCanvasRef.value;
  const card = cardRef.value;
  if (!canvas || !card) return;
  const resize = () => {
    const rect = card.getBoundingClientRect();
    if (!rect.width || !rect.height) return;
    const dpr = Math.min(window.devicePixelRatio || 1, 1.5);
    canvasW = rect.width;
    canvasH = rect.height;
    canvas.width = Math.round(canvasW * dpr);
    canvas.height = Math.round(canvasH * dpr);
    const ctx = canvas.getContext("2d");
    if (ctx) ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    if (stars.length === 0) {
      const hues = ["125,211,252", "253,230,138", "196,181,253", "248,250,252"];
      stars = Array.from({ length: 42 }, (_, idx) => ({
        x: Math.random() * canvasW,
        y: Math.random() * canvasH,
        vx: (Math.random() - 0.5) * 0.22,
        vy: -0.1 - Math.random() * 0.24,
        r: 0.9 + Math.random() * 1.9,
        alpha: 0.25 + Math.random() * 0.55,
        phase: Math.random() * Math.PI * 2,
        hue: hues[idx % hues.length] ?? "248,250,252",
      }));
    }
  };
  resize();
  particleObs?.disconnect();
  particleObs = new ResizeObserver(resize);
  particleObs.observe(card);

  window.cancelAnimationFrame(particleRaf);
  if (reducedMotion.value) return;

  let lastFrame = 0;
  const draw = (now: number) => {
    particleRaf = window.requestAnimationFrame(draw);
    if (now - lastFrame < 30) return;
    lastFrame = now;
    const ctx = canvas.getContext("2d");
    if (!ctx || !canvasW || !canvasH) return;
    ctx.clearRect(0, 0, canvasW, canvasH);
    const t = now / 1000;
    for (const s of stars) {
      s.x += s.vx;
      s.y += s.vy;
      if (s.y < -8) {
        s.y = canvasH + 8;
        s.x = Math.random() * canvasW;
      }
      if (s.x < -8) s.x = canvasW + 8;
      if (s.x > canvasW + 8) s.x = -8;
      const twinkle = 0.55 + 0.45 * Math.sin(t * 2.1 + s.phase);
      ctx.fillStyle = `rgba(${s.hue}, ${(s.alpha * twinkle).toFixed(3)})`;
      ctx.beginPath();
      ctx.arc(s.x, s.y, s.r, 0, Math.PI * 2);
      ctx.fill();
    }
    if (sparks.length > 0) {
      const alive: Spark[] = [];
      for (const sp of sparks) {
        sp.life += 1;
        if (sp.life >= sp.maxLife) continue;
        sp.x += sp.vx;
        sp.y += sp.vy;
        sp.vy += 0.045;
        sp.vx *= 0.985;
        const opacity = 1 - sp.life / sp.maxLife;
        ctx.globalAlpha = opacity;
        ctx.fillStyle = sp.color;
        ctx.beginPath();
        ctx.arc(sp.x, sp.y, sp.r * (0.5 + 0.5 * opacity), 0, Math.PI * 2);
        ctx.fill();
        alive.push(sp);
      }
      ctx.globalAlpha = 1;
      sparks = alive;
    }
  };
  particleRaf = window.requestAnimationFrame(draw);
}

const previewMode = computed(() => {
  const preview = String(Array.isArray(route.query.preview) ? route.query.preview[0] : route.query.preview || "");
  return preview === "1" || route.query.preview_user !== undefined;
});

const hasUsage = computed(() => {
  const r = report.value;
  if (!r) return false;
  return r.total_gpu_hours > 0 || r.total_cpu_hours > 0 || r.active_days > 0 || r.total_points_spent > 0;
});

const computeTotalHours = computed(() => {
  const r = report.value;
  if (!r) return 0;
  return Math.max(0, (r.total_gpu_hours || 0) + (r.total_cpu_hours || 0));
});

const gpuSharePct = computed(() => {
  const total = computeTotalHours.value;
  if (total <= 0) return 0;
  return Math.round(((report.value?.total_gpu_hours || 0) / total) * 1000) / 10;
});

const cpuSharePct = computed(() => {
  const total = computeTotalHours.value;
  if (total <= 0) return 0;
  return Math.max(0, Math.round((100 - gpuSharePct.value) * 10) / 10);
});

const slides = computed<{ key: SlideKey; label: string }[]>(() => {
  if (!report.value) return [];
  if (!hasUsage.value) {
    return [
      { key: "cover", label: "封面" },
      { key: "overview", label: "用量总览" },
      { key: "closing", label: "年度总结" },
    ];
  }
  return [
    { key: "cover", label: "封面" },
    { key: "overview", label: "用量总览" },
    { key: "peak", label: "高光时刻" },
    { key: "schedule", label: "作息人设" },
    { key: "closing", label: "年度总结" },
  ];
});

const activeKey = computed<SlideKey>(() => slides.value[current.value]?.key ?? "cover");
const displayName = computed(() => {
  const r = report.value;
  if (!r) return "";
  return r.real_name ? `${r.real_name} · @${r.username}` : `@${r.username}`;
});

function client() {
  return new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
}

function errorText(e: any): string {
  return e?.message ?? String(e);
}

function fmtNumber(value: number, digits: number): string {
  return Number(value || 0).toLocaleString("zh-CN", { maximumFractionDigits: digits });
}

function fmtHours(value: number): string {
  return `${fmtNumber(value, 1)} 小时`;
}

function fmtPoints(value: number): string {
  return `${fmtNumber(value, 2)} 积分`;
}

const lateNightText = computed(() => `${fmtNumber((report.value?.late_night_ratio ?? 0) * 100, 1)}%`);

function hourLabel(hour: number): string {
  return `${String(hour).padStart(2, "0")}:00`;
}

function formatLatest(raw: string | null): string {
  if (!raw) return "-";
  const text = formatServerMinute(raw);
  return text === "-" ? "-" : text.slice(5);
}

function barMinutes(hour: number): number {
  return Number(report.value?.hourly_minutes?.[hour] ?? 0);
}

const hourlyMax = computed(() => Math.max(1, ...(report.value?.hourly_minutes ?? [0])));

function barHeight(hour: number): string {
  const minutes = barMinutes(hour);
  if (minutes <= 0) return "4%";
  return `${Math.max(10, Math.round((minutes / hourlyMax.value) * 100))}%`;
}

function barClass(hour: number): string[] {
  const classes: string[] = [];
  if (hour < 6) classes.push("is-night");
  if (report.value?.peak_hour === hour) classes.push("is-peak");
  return classes;
}

function barTitle(hour: number): string {
  return `${hourLabel(hour)} · ${barMinutes(hour)} 分钟`;
}

const hourlyAria = computed(() => {
  const r = report.value;
  if (!r) return "";
  const peak = r.peak_hour !== null ? hourLabel(r.peak_hour) : "-";
  return `一天 24 小时的活跃分布，高峰时段 ${peak}，深夜占比 ${lateNightText.value}`;
});

let requestSeq = 0;
async function load(): Promise<void> {
  const seq = ++requestSeq;
  loading.value = true;
  error.value = "";
  report.value = null;
  current.value = 0;
  slideDir.value = 1;
  try {
    if (previewMode.value) {
      const rawUser = String(Array.isArray(route.query.preview_user) ? route.query.preview_user[0] : route.query.preview_user || "").trim();
      const rawYear = Number(Array.isArray(route.query.year) ? route.query.year[0] : route.query.year || 0);
      const data = await client().getAdminAnnualReviewPreview({
        username: rawUser || undefined,
        year: Number.isFinite(rawYear) && rawYear > 0 ? rawYear : undefined,
      });
      if (seq === requestSeq) report.value = data;
    } else {
      const data = await client().getUserAnnualReview();
      if (seq === requestSeq) report.value = data;
    }
  } catch (e) {
    if (seq === requestSeq) error.value = errorText(e);
  } finally {
    if (seq === requestSeq) {
      loading.value = false;
      if (report.value) {
        await nextTick();
        initParticles();
        runCountUp();
      }
    }
  }
}

function goBack() {
  if (previewMode.value) {
    void router.push({ path: "/admin/fun", query: { tab: "annual-review" } });
  } else {
    void router.push("/user/balance");
  }
}

function goTo(index: number) {
  const max = slides.value.length - 1;
  const clamped = Math.min(Math.max(index, 0), max);
  if (clamped === current.value) return;
  slideDir.value = clamped > current.value ? 1 : -1;
  current.value = clamped;
}

function prev() {
  goTo(current.value - 1);
}

function next() {
  goTo(current.value + 1);
}

function restart() {
  goTo(0);
}

async function exportCard() {
  const data = report.value;
  if (!data || exporting.value) return;
  exporting.value = true;
  try {
    await downloadAnnualReviewCard(data);
    ElMessage.success("纪念卡片已保存");
  } catch (e) {
    ElMessage.error(errorText(e));
  } finally {
    exporting.value = false;
  }
}

function onKeydown(event: KeyboardEvent) {
  if (!report.value || loading.value) return;
  const target = event.target as HTMLElement | null;
  if (target?.closest?.("input, textarea, select, [contenteditable='true']")) return;
  if (event.metaKey || event.ctrlKey || event.altKey) return;
  if (event.key === "ArrowRight") {
    event.preventDefault();
    next();
  } else if (event.key === "ArrowLeft") {
    event.preventDefault();
    prev();
  } else if (event.key === "Home") {
    event.preventDefault();
    goTo(0);
  } else if (event.key === "End") {
    event.preventDefault();
    goTo(slides.value.length - 1);
  }
}

let touchStartX = 0;
let touchStartY = 0;

function onTouchStart(event: TouchEvent) {
  const touch = event.touches[0];
  if (!touch) return;
  touchStartX = touch.clientX;
  touchStartY = touch.clientY;
}

function onTouchEnd(event: TouchEvent) {
  const touch = event.changedTouches[0];
  if (!touch) return;
  const dx = touch.clientX - touchStartX;
  const dy = touch.clientY - touchStartY;
  if (Math.abs(dx) < 60 || Math.abs(dx) <= Math.abs(dy)) return;
  if (dx < 0) next();
  else prev();
}

let motionQuery: MediaQueryList | undefined;
function onMotionChange(event: MediaQueryListEvent) {
  reducedMotion.value = event.matches;
}

watch(activeKey, (key) => {
  if (!report.value) return;
  runCountUp();
  if (key === "closing") {
    window.setTimeout(spawnBurst, 220);
  }
});

watch(
  () => route.fullPath,
  () => {
    if (route.path === "/user/annual-review") void load();
  },
);

onMounted(() => {
  if (typeof window !== "undefined") {
    motionQuery = window.matchMedia?.("(prefers-reduced-motion: reduce)");
    if (motionQuery) {
      reducedMotion.value = motionQuery.matches;
      motionQuery.addEventListener?.("change", onMotionChange);
    }
  }
  window.addEventListener("keydown", onKeydown);
  void load();
});

onBeforeUnmount(() => {
  window.removeEventListener("keydown", onKeydown);
  motionQuery?.removeEventListener?.("change", onMotionChange);
  window.cancelAnimationFrame(countRaf);
  window.cancelAnimationFrame(particleRaf);
  particleObs?.disconnect();
});
</script>

<style scoped>
.annual-review-page {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 14px;
  width: 100%;
  max-width: 980px;
  margin: 0 auto;
  padding: 4px 0 28px;
}
.ar-topbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  width: 100%;
  min-height: 32px;
}
.ar-back { padding-left: 0; }
.ar-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 16px;
  width: 100%;
  max-width: 560px;
  min-height: 340px;
  margin: 20px auto;
  padding: 36px 24px;
  border: 1px solid rgba(148, 163, 184, 0.22);
  border-radius: 26px;
  background: linear-gradient(155deg, #0b1224, #141b3d);
  color: #cbd5e1;
  text-align: center;
  box-shadow: 0 24px 54px rgba(15, 23, 42, 0.22);
}
.ar-loader-ring {
  width: 44px;
  height: 44px;
  border-radius: 50%;
  border: 3px solid rgba(56, 189, 248, 0.2);
  border-top-color: #38bdf8;
  border-right-color: #fbbf24;
  animation: arSpin 0.9s linear infinite;
}
.ar-state-title { margin: 0; color: #f8fafc; font-size: 17px; font-weight: 700; }
.ar-shell { display: flex; flex-direction: column; align-items: center; gap: 16px; width: 100%; }

/* 主题画布卡片 */
.ar-card {
  --orb1: rgba(56, 189, 248, 0.42);
  --orb2: rgba(251, 191, 36, 0.30);
  --orb3: rgba(168, 85, 247, 0.32);
  --bg1: #070b1a;
  --bg2: #111936;
  --bg3: #091328;
  --mx: 50%;
  --my: 20%;
  --spot-op: 0;
  position: relative;
  width: 100%;
  min-height: 600px;
  padding: clamp(22px, 4.6vw, 44px);
  padding-top: clamp(44px, 5.5vw, 56px);
  overflow: hidden;
  border: 1px solid rgba(148, 163, 184, 0.26);
  border-radius: 30px;
  background: linear-gradient(150deg, var(--bg1) 0%, var(--bg2) 52%, var(--bg3) 100%);
  box-shadow:
    0 28px 70px rgba(7, 11, 26, 0.48),
    inset 0 1px 0 rgba(255, 255, 255, 0.12);
  color: #e2e8f0;
  display: flex;
  flex-direction: column;
  transition: background 0.7s ease, border-color 0.5s ease;
}
.ar-theme-cover {
  --orb1: rgba(56, 189, 248, 0.45);
  --orb2: rgba(251, 191, 36, 0.32);
  --orb3: rgba(139, 92, 246, 0.38);
}
.ar-theme-overview {
  --orb1: rgba(14, 165, 233, 0.42);
  --orb2: rgba(16, 185, 129, 0.34);
  --orb3: rgba(99, 102, 241, 0.34);
  --bg2: #0d1f36;
}
.ar-theme-peak {
  --orb1: rgba(245, 158, 11, 0.42);
  --orb2: rgba(244, 63, 94, 0.34);
  --orb3: rgba(139, 92, 246, 0.30);
  --bg2: #1f142e;
}
.ar-theme-schedule {
  --orb1: rgba(129, 140, 248, 0.44);
  --orb2: rgba(251, 191, 36, 0.30);
  --orb3: rgba(56, 189, 248, 0.32);
  --bg1: #060918;
  --bg2: #15143b;
}
.ar-theme-closing {
  --orb1: rgba(251, 191, 36, 0.44);
  --orb2: rgba(56, 189, 248, 0.38);
  --orb3: rgba(236, 72, 153, 0.30);
  --bg2: #1a1638;
}

/* 动态极光层 */
.ar-bg {
  position: absolute;
  inset: 0;
  pointer-events: none;
  overflow: hidden;
}
.ar-orb {
  position: absolute;
  border-radius: 50%;
  filter: blur(72px);
  opacity: 0.78;
  will-change: transform;
  transition: background 0.8s ease;
}
.ar-orb-1 {
  width: 460px;
  height: 460px;
  top: -170px;
  left: -120px;
  background: radial-gradient(circle, var(--orb1) 0%, transparent 70%);
  animation: arDrift1 14s ease-in-out infinite alternate;
}
.ar-orb-2 {
  width: 420px;
  height: 420px;
  right: -130px;
  bottom: -150px;
  background: radial-gradient(circle, var(--orb2) 0%, transparent 70%);
  animation: arDrift2 16s ease-in-out infinite alternate;
}
.ar-orb-3 {
  width: 340px;
  height: 340px;
  top: 38%;
  left: 52%;
  background: radial-gradient(circle, var(--orb3) 0%, transparent 72%);
  animation: arDrift3 18s ease-in-out infinite alternate;
}
.ar-grid-mesh {
  position: absolute;
  inset: 0;
  background-image:
    linear-gradient(rgba(148, 163, 184, 0.055) 1px, transparent 1px),
    linear-gradient(90deg, rgba(148, 163, 184, 0.055) 1px, transparent 1px);
  background-size: 44px 44px;
  mask-image: radial-gradient(ellipse 80% 70% at 50% 45%, #000 20%, transparent 85%);
}
.ar-spotlight {
  position: absolute;
  inset: 0;
  opacity: var(--spot-op);
  background: radial-gradient(420px circle at var(--mx) var(--my), rgba(255, 255, 255, 0.09), transparent 62%);
  transition: opacity 0.35s ease;
}
.ar-particles {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
}

/* 顶部故事进度条 */
.ar-story-progress {
  position: absolute;
  top: 18px;
  left: clamp(20px, 4vw, 38px);
  right: clamp(20px, 4vw, 38px);
  z-index: 3;
  display: flex;
  gap: 8px;
}
.ar-seg {
  position: relative;
  flex: 1;
  height: 4px;
  padding: 6px 0;
  border: 0;
  background: transparent;
  cursor: pointer;
}
.ar-seg::before {
  content: "";
  position: absolute;
  inset: 6px 0;
  border-radius: 999px;
  background: rgba(255, 255, 255, 0.16);
}
.ar-seg-fill {
  position: absolute;
  inset: 6px 0;
  border-radius: 999px;
  background: linear-gradient(90deg, #38bdf8, #fbbf24);
  transform-origin: left center;
  transform: scaleX(0);
  transition: transform 0.45s cubic-bezier(0.22, 1, 0.36, 1);
}
.ar-seg.done .ar-seg-fill,
.ar-seg.active .ar-seg-fill {
  transform: scaleX(1);
}
.ar-seg.active .ar-seg-fill {
  box-shadow: 0 0 12px rgba(251, 191, 36, 0.65);
}

/* 幻灯片内容区 */
.ar-slide {
  position: relative;
  z-index: 2;
  display: flex;
  flex: 1;
  flex-direction: column;
  justify-content: center;
  gap: 18px;
  min-height: 490px;
  width: 100%;
}

/* 分批入场动效 */
.ar-enter {
  opacity: 0;
  animation: arPopIn 0.62s cubic-bezier(0.16, 1, 0.3, 1) forwards;
  animation-delay: var(--d, 0ms);
}

/* 封面 */
.ar-cover {
  position: relative;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 16px;
  text-align: center;
  padding: 16px 0;
}
.ar-year-watermark {
  position: absolute;
  top: 50%;
  left: 50%;
  transform: translate(-50%, -56%);
  font-size: clamp(120px, 24vw, 240px);
  font-weight: 900;
  letter-spacing: -0.05em;
  line-height: 1;
  color: transparent;
  -webkit-text-stroke: 1.5px rgba(148, 163, 184, 0.14);
  background: linear-gradient(180deg, rgba(125, 211, 252, 0.14), rgba(251, 191, 36, 0.02));
  -webkit-background-clip: text;
  background-clip: text;
  user-select: none;
  pointer-events: none;
}
.ar-orbital-badge {
  position: relative;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 7px 18px;
  border-radius: 999px;
  border: 1px solid rgba(125, 211, 252, 0.36);
  background: rgba(15, 23, 42, 0.52);
  backdrop-filter: blur(12px);
  box-shadow: 0 0 28px rgba(56, 189, 248, 0.24);
}
.ar-orbital-ring {
  position: absolute;
  inset: -4px;
  border-radius: 999px;
  border: 1px dashed rgba(251, 191, 36, 0.42);
  animation: arPulseRing 3s ease-in-out infinite;
}
.ar-kicker {
  color: #7dd3fc;
  font-size: 13.5px;
  font-weight: 700;
  letter-spacing: 0.18em;
}
.ar-cover-name {
  margin: 4px 0 0;
  font-size: clamp(32px, 5.8vw, 52px);
  font-weight: 850;
  letter-spacing: -0.02em;
  line-height: 1.18;
  background: linear-gradient(110deg, #ffffff 10%, #bae6fd 45%, #fde68a 82%, #ffffff 100%);
  background-size: 220% auto;
  -webkit-background-clip: text;
  background-clip: text;
  color: transparent;
  animation: arPopIn 0.62s cubic-bezier(0.16, 1, 0.3, 1) forwards, arShimmer 6s linear infinite;
  animation-delay: var(--d, 0ms), 0.6s;
  overflow-wrap: anywhere;
}
.ar-cover-range {
  margin: 0;
  color: rgba(148, 163, 184, 0.92);
  font-size: 13px;
  font-variant-numeric: tabular-nums;
}
.ar-greeting {
  max-width: 580px;
  margin: 0;
  padding: 14px 20px;
  border: 1px solid rgba(251, 191, 36, 0.28);
  border-radius: 16px;
  background: linear-gradient(135deg, rgba(251, 191, 36, 0.11), rgba(244, 114, 182, 0.06));
  backdrop-filter: blur(10px);
  color: #fde68a;
  font-size: 15px;
  line-height: 1.75;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}
.ar-greeting-bottom { width: 100%; max-width: none; }
.ar-cover-hint { margin: 0; color: rgba(203, 213, 225, 0.85); font-size: 14.5px; }
.ar-cover-cta { margin-top: 6px; }

/* 渐变发光主按钮 */
.ar-hero-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  padding: 12px 28px;
  border: 0;
  border-radius: 999px;
  background: linear-gradient(135deg, #38bdf8 0%, #6366f1 52%, #f59e0b 100%);
  background-size: 180% 180%;
  color: #ffffff;
  font-size: 15px;
  font-weight: 700;
  letter-spacing: 0.04em;
  cursor: pointer;
  box-shadow: 0 12px 30px -6px rgba(56, 189, 248, 0.55);
  transition: transform 0.22s ease, box-shadow 0.22s ease, background-position 0.4s ease;
}
.ar-hero-btn:hover:not(:disabled) {
  transform: translateY(-2px) scale(1.02);
  background-position: 100% 50%;
  box-shadow: 0 16px 36px -4px rgba(245, 158, 11, 0.55);
}
.ar-hero-btn:active:not(:disabled) {
  transform: translateY(0) scale(0.99);
}
.ar-hero-btn:disabled { opacity: 0.65; cursor: not-allowed; }
.ar-ghost-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 11px 22px;
  border: 1px solid rgba(148, 163, 184, 0.34);
  border-radius: 999px;
  background: rgba(15, 23, 42, 0.42);
  color: #e2e8f0;
  font-size: 14.5px;
  font-weight: 600;
  cursor: pointer;
  backdrop-filter: blur(8px);
  transition: border-color 0.2s ease, background-color 0.2s ease, transform 0.2s ease;
}
.ar-ghost-btn:hover {
  border-color: rgba(125, 211, 252, 0.65);
  background: rgba(56, 189, 248, 0.14);
  transform: translateY(-1px);
}

.ar-step {
  align-self: flex-start;
  padding: 5px 14px;
  border: 1px solid rgba(125, 211, 252, 0.32);
  border-radius: 999px;
  background: rgba(56, 189, 248, 0.14);
  backdrop-filter: blur(8px);
  color: #7dd3fc;
  font-size: 12px;
  font-weight: 700;
  letter-spacing: 0.1em;
}
.ar-slide-title {
  margin: 0;
  color: #f8fafc;
  font-size: clamp(22px, 3.6vw, 31px);
  font-weight: 850;
  line-height: 1.3;
  letter-spacing: -0.015em;
}

/* 彩色玻璃数据卡片：严格 3×2 对称网格，杜绝孤立行与数字折行 */
.ar-stat-grid { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 14px; }
.ar-stat,
.ar-peak-card,
.ar-mini,
.ar-summary-item {
  --accent: #38bdf8;
  position: relative;
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 18px 20px;
  border: 1px solid rgba(148, 163, 184, 0.18);
  border-radius: 18px;
  background: linear-gradient(155deg, rgba(30, 41, 59, 0.66), rgba(15, 23, 42, 0.56));
  backdrop-filter: blur(12px);
  overflow: hidden;
  transition: transform 0.25s cubic-bezier(0.22, 1, 0.36, 1), border-color 0.25s ease, box-shadow 0.25s ease;
}
.ar-stat::before,
.ar-peak-card::before,
.ar-mini::before,
.ar-summary-item::before {
  content: "";
  position: absolute;
  top: 0;
  left: 16px;
  right: 16px;
  height: 2px;
  border-radius: 999px;
  background: linear-gradient(90deg, transparent, var(--accent), transparent);
  opacity: 0.85;
}
.ar-stat:hover,
.ar-peak-card:hover,
.ar-mini:hover,
.ar-summary-item:hover {
  transform: translateY(-3px);
  border-color: rgba(255, 255, 255, 0.28);
  box-shadow: 0 14px 30px -12px rgba(0, 0, 0, 0.55);
}
.ar-accent-cyan { --accent: #38bdf8; }
.ar-accent-indigo { --accent: #818cf8; }
.ar-accent-emerald { --accent: #34d399; }
.ar-accent-amber { --accent: #fbbf24; }
.ar-accent-rose { --accent: #fb7185; }
.ar-accent-sky { --accent: #7dd3fc; }
.ar-accent-violet { --accent: #c084fc; }

.ar-stat span,
.ar-peak-card span,
.ar-mini span,
.ar-summary-item span {
  color: rgba(148, 163, 184, 0.95);
  font-size: 12.5px;
  font-weight: 500;
}
.ar-stat strong {
  display: inline-flex;
  align-items: baseline;
  flex-wrap: nowrap;
  gap: 5px;
  color: #f8fafc;
  font-size: clamp(19px, 2.3vw, 27px);
  font-weight: 800;
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
  line-height: 1.2;
}
.ar-stat strong.is-date {
  font-size: clamp(18px, 2.1vw, 24px);
}
.ar-stat strong em {
  font-style: normal;
  font-size: 13px;
  font-weight: 600;
  color: rgba(148, 163, 184, 0.9);
}
.ar-ratio-card {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 13px 18px;
  border: 1px solid rgba(148, 163, 184, 0.16);
  border-radius: 16px;
  background: rgba(15, 23, 42, 0.5);
  backdrop-filter: blur(10px);
}
.ar-ratio-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  font-size: 12.5px;
  font-weight: 600;
  color: #cbd5e1;
  font-variant-numeric: tabular-nums;
}
.ar-ratio-head span {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}
.ar-swatch {
  display: inline-block;
  width: 8px;
  height: 8px;
  border-radius: 999px;
}
.ar-swatch.is-gpu { background: #38bdf8; box-shadow: 0 0 8px rgba(56, 189, 248, 0.7); }
.ar-swatch.is-cpu { background: #818cf8; box-shadow: 0 0 8px rgba(129, 140, 248, 0.7); }
.ar-ratio-track {
  display: flex;
  height: 8px;
  border-radius: 999px;
  overflow: hidden;
  background: rgba(148, 163, 184, 0.14);
}
.ar-ratio-gpu {
  height: 100%;
  background: linear-gradient(90deg, #0ea5e9, #38bdf8);
  transition: width 0.8s cubic-bezier(0.16, 1, 0.3, 1);
}
.ar-ratio-cpu {
  height: 100%;
  background: linear-gradient(90deg, #6366f1, #a78bfa);
  transition: width 0.8s cubic-bezier(0.16, 1, 0.3, 1);
}
.ar-peak-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 14px; }
.ar-peak-card strong {
  color: #f8fafc;
  font-size: clamp(19px, 2.8vw, 25px);
  font-weight: 800;
  overflow-wrap: anywhere;
}
.ar-peak-card small { color: rgba(203, 213, 225, 0.82); font-size: 12.5px; line-height: 1.5; }

/* 人设与 24 小时音频柱动效 */
.ar-persona { display: flex; flex-direction: column; gap: 6px; }
.ar-persona-title {
  font-size: clamp(32px, 5.4vw, 48px);
  font-weight: 900;
  line-height: 1.18;
  background: linear-gradient(110deg, #fde68a 0%, #fbbf24 40%, #f472b6 75%, #fde68a 100%);
  background-size: 200% auto;
  -webkit-background-clip: text;
  background-clip: text;
  color: transparent;
  animation: arShimmer 5s linear infinite;
}
.ar-persona-sub { color: rgba(226, 232, 240, 0.92); font-size: 15px; }
.ar-chart {
  display: flex;
  align-items: flex-end;
  gap: 5px;
  height: 164px;
  padding: 16px 14px 0;
  border: 1px solid rgba(148, 163, 184, 0.18);
  border-radius: 18px;
  background: rgba(7, 11, 26, 0.52);
  backdrop-filter: blur(10px);
}
.ar-bar-wrap { display: flex; flex: 1; align-items: flex-end; height: 100%; min-width: 0; }
.ar-bar {
  width: 100%;
  min-height: 4%;
  border-radius: 6px 6px 2px 2px;
  background: linear-gradient(180deg, #38bdf8, #2563eb);
  transform-origin: bottom center;
  transform: scaleY(0.08);
  opacity: 0.45;
  transition: transform 0.65s cubic-bezier(0.16, 1, 0.3, 1), opacity 0.45s ease;
  transition-delay: var(--bd, 0ms);
}
.ar-bar.is-ready {
  transform: scaleY(1);
  opacity: 1;
}
.ar-bar.is-night {
  background: linear-gradient(180deg, #a78bfa, #4f46e5);
}
.ar-bar.is-peak {
  background: linear-gradient(180deg, #fde68a, #f59e0b);
  box-shadow: 0 0 18px rgba(251, 191, 36, 0.65);
}
.ar-chart-axis {
  display: flex;
  justify-content: space-between;
  padding: 0 6px;
  color: rgba(148, 163, 184, 0.85);
  font-size: 11px;
  font-variant-numeric: tabular-nums;
}
.ar-schedule-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(140px, 1fr)); gap: 12px; }
.ar-mini strong { color: #f8fafc; font-size: 19px; font-weight: 800; font-variant-numeric: tabular-nums; }
.ar-note { margin: 0; color: rgba(148, 163, 184, 0.85); font-size: 12.5px; line-height: 1.6; }
.ar-empty-note { margin: 0; color: #fde68a; font-size: 14.5px; line-height: 1.7; }

/* 结尾分位高光块 */
.ar-percentile {
  position: relative;
  display: flex;
  align-items: baseline;
  flex-wrap: wrap;
  gap: 6px 12px;
  padding: 18px 22px;
  overflow: hidden;
  border: 1px solid rgba(251, 191, 36, 0.34);
  border-radius: 20px;
  background: linear-gradient(135deg, rgba(251, 191, 36, 0.14), rgba(56, 189, 248, 0.08));
  box-shadow: 0 12px 34px -14px rgba(251, 191, 36, 0.45);
}
.ar-percentile-glow {
  position: absolute;
  inset: 0;
  background: linear-gradient(105deg, transparent 30%, rgba(255, 255, 255, 0.12) 50%, transparent 70%);
  transform: translateX(-100%);
  animation: arSweep 3.8s ease-in-out infinite;
  pointer-events: none;
}
.ar-percentile strong {
  font-size: clamp(38px, 6.5vw, 56px);
  font-weight: 900;
  font-variant-numeric: tabular-nums;
  line-height: 1.05;
  background: linear-gradient(120deg, #fef08a, #fbbf24, #fb7185);
  -webkit-background-clip: text;
  background-clip: text;
  color: transparent;
}
.ar-percentile span { color: rgba(241, 245, 249, 0.94); font-size: 15px; font-weight: 500; }
.ar-summary-list { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 12px; }
.ar-summary-item strong { color: #f8fafc; font-size: 18px; font-weight: 800; overflow-wrap: anywhere; }
.ar-actions { display: flex; flex-wrap: wrap; align-items: center; gap: 12px; }
.ar-export-note { margin-top: -6px; }

/* 底部控制 */
.ar-controls { display: flex; align-items: center; justify-content: center; flex-wrap: wrap; gap: 12px 16px; }
.ar-dots { display: flex; align-items: center; gap: 8px; }
.ar-dot {
  width: 9px;
  height: 9px;
  padding: 0;
  border: 0;
  border-radius: 999px;
  background: #cbd5e1;
  cursor: pointer;
  transition: width 0.24s cubic-bezier(0.22, 1, 0.36, 1), background-color 0.24s ease;
}
.ar-dot.active { width: 28px; background: linear-gradient(90deg, #2563eb, #38bdf8); }
.ar-dot:focus-visible { outline: 2px solid rgba(37, 99, 235, 0.55); outline-offset: 2px; }
.ar-foot { display: flex; align-items: center; gap: 12px; color: #64748b; font-size: 12.5px; font-variant-numeric: tabular-nums; }
.ar-keyboard-hint { color: #94a3b8; }

/* 双向 3D 翻页过渡 */
.ar-slide-next-enter-active,
.ar-slide-next-leave-active,
.ar-slide-prev-enter-active,
.ar-slide-prev-leave-active {
  transition: opacity 0.34s cubic-bezier(0.22, 1, 0.36, 1), transform 0.34s cubic-bezier(0.22, 1, 0.36, 1), filter 0.34s ease;
}
.ar-slide-next-enter-from { opacity: 0; transform: translateX(36px) scale(0.97); filter: blur(4px); }
.ar-slide-next-leave-to { opacity: 0; transform: translateX(-36px) scale(0.97); filter: blur(4px); }
.ar-slide-prev-enter-from { opacity: 0; transform: translateX(-36px) scale(0.97); filter: blur(4px); }
.ar-slide-prev-leave-to { opacity: 0; transform: translateX(36px) scale(0.97); filter: blur(4px); }

@keyframes arSpin { to { transform: rotate(360deg); } }
@keyframes arPopIn {
  from { opacity: 0; transform: translateY(18px) scale(0.97); }
  to { opacity: 1; transform: translateY(0) scale(1); }
}
@keyframes arShimmer {
  0% { background-position: 0% 50%; }
  100% { background-position: 220% 50%; }
}
@keyframes arPulseRing {
  0%, 100% { transform: scale(1); opacity: 0.5; }
  50% { transform: scale(1.06); opacity: 0.95; }
}
@keyframes arSweep {
  0%, 35% { transform: translateX(-110%); }
  65%, 100% { transform: translateX(130%); }
}
@keyframes arDrift1 {
  0% { transform: translate(0, 0) scale(1); }
  100% { transform: translate(65px, 45px) scale(1.16); }
}
@keyframes arDrift2 {
  0% { transform: translate(0, 0) scale(1); }
  100% { transform: translate(-70px, -40px) scale(1.14); }
}
@keyframes arDrift3 {
  0% { transform: translate(-20%, -20%) scale(0.95); }
  100% { transform: translate(15%, 15%) scale(1.18); }
}

.is-reduced .ar-orb,
.is-reduced .ar-orbital-ring,
.is-reduced .ar-percentile-glow,
.is-reduced .ar-cover-name,
.is-reduced .ar-persona-title { animation: none; }
.is-reduced .ar-enter { opacity: 1; animation: none; }
.is-reduced .ar-slide-next-enter-active,
.is-reduced .ar-slide-next-leave-active,
.is-reduced .ar-slide-prev-enter-active,
.is-reduced .ar-slide-prev-leave-active,
.is-reduced .ar-bar,
.is-reduced .ar-dot { transition: none; }

@media (max-width: 720px) {
  .ar-stat-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 10px; }
  .ar-peak-grid,
  .ar-summary-list { grid-template-columns: 1fr; gap: 10px; }
  .ar-stat { padding: 14px; }
  .ar-stat strong { font-size: clamp(16px, 4.6vw, 20px); }
}
@media (max-width: 640px) {
  .ar-card { min-height: 0; padding: 38px 16px 22px; border-radius: 22px; }
  .ar-slide { min-height: 0; }
  .ar-chart { height: 132px; padding: 12px 8px 0; gap: 2px; }
  .ar-controls { width: 100%; }
  .ar-controls .el-button { padding: 8px 12px; }
}
@media (prefers-reduced-motion: reduce) {
  .ar-orb,
  .ar-orbital-ring,
  .ar-percentile-glow,
  .ar-cover-name,
  .ar-persona-title { animation: none; }
  .ar-enter { opacity: 1; animation: none; }
  .ar-slide-next-enter-active,
  .ar-slide-next-leave-active,
  .ar-slide-prev-enter-active,
  .ar-slide-prev-leave-active,
  .ar-bar,
  .ar-dot { transition: none; }
}
</style>
