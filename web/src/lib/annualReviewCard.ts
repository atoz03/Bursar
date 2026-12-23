import type { AnnualReviewReport } from "./api";
import { authState } from "./authStore";

// 在浏览器本地把年度回顾画成一张 3:4 的纪念卡片并下载，不经过服务器。
const CARD_W = 1080;
const CARD_H = 1440;

function fmtNumber(value: number, digits: number): string {
  return Number(value || 0).toLocaleString("zh-CN", { maximumFractionDigits: digits });
}

function roundedRect(ctx: CanvasRenderingContext2D, x: number, y: number, w: number, h: number, r: number) {
  const radius = Math.min(r, w / 2, h / 2);
  ctx.beginPath();
  ctx.moveTo(x + radius, y);
  ctx.arcTo(x + w, y, x + w, y + h, radius);
  ctx.arcTo(x + w, y + h, x, y + h, radius);
  ctx.arcTo(x, y + h, x, y, radius);
  ctx.arcTo(x, y, x + w, y, radius);
  ctx.closePath();
}

function wrapLines(ctx: CanvasRenderingContext2D, text: string, maxWidth: number): string[] {
  const lines: string[] = [];
  for (const paragraph of String(text || "").split("\n")) {
    let line = "";
    for (const char of Array.from(paragraph)) {
      const next = line + char;
      if (line && ctx.measureText(next).width > maxWidth) {
        lines.push(line);
        line = char;
      } else {
        line = next;
      }
    }
    lines.push(line);
  }
  return lines;
}

function hasUsage(report: AnnualReviewReport): boolean {
  return report.total_gpu_hours > 0 || report.total_cpu_hours > 0 || report.active_days > 0 || report.total_points_spent > 0;
}

function drawCard(report: AnnualReviewReport): HTMLCanvasElement {
  const canvas = document.createElement("canvas");
  canvas.width = CARD_W;
  canvas.height = CARD_H;
  const ctx = canvas.getContext("2d");
  if (!ctx) throw new Error("当前浏览器不支持 Canvas");

  // 背景与光晕
  const bg = ctx.createLinearGradient(0, 0, CARD_W, CARD_H);
  bg.addColorStop(0, "#0b1224");
  bg.addColorStop(0.55, "#141b3d");
  bg.addColorStop(1, "#0b1730");
  ctx.fillStyle = bg;
  ctx.fillRect(0, 0, CARD_W, CARD_H);

  const glow1 = ctx.createRadialGradient(180, 120, 0, 180, 120, 520);
  glow1.addColorStop(0, "rgba(56, 189, 248, 0.32)");
  glow1.addColorStop(1, "rgba(56, 189, 248, 0)");
  ctx.fillStyle = glow1;
  ctx.fillRect(0, 0, CARD_W, CARD_H);

  const glow2 = ctx.createRadialGradient(CARD_W - 120, CARD_H - 180, 0, CARD_W - 120, CARD_H - 180, 560);
  glow2.addColorStop(0, "rgba(251, 191, 36, 0.22)");
  glow2.addColorStop(1, "rgba(251, 191, 36, 0)");
  ctx.fillStyle = glow2;
  ctx.fillRect(0, 0, CARD_W, CARD_H);

  // 细边框
  ctx.strokeStyle = "rgba(148, 163, 184, 0.22)";
  ctx.lineWidth = 2;
  roundedRect(ctx, 36, 36, CARD_W - 72, CARD_H - 72, 36);
  ctx.stroke();

  const platformName = authState.platformName || "Bursar";
  const pad = 84;
  const fontFamily = '"PingFang SC", "Hiragino Sans GB", "Microsoft YaHei", "Noto Sans CJK SC", sans-serif';
  const maxWidth = CARD_W - pad * 2;

  ctx.textBaseline = "alphabetic";
  ctx.textAlign = "left";

  // 顶部品牌行
  ctx.font = `600 26px ${fontFamily}`;
  ctx.fillStyle = "rgba(148, 197, 255, 0.85)";
  ctx.fillText(`${platformName} · 年度回顾`, pad, 124);

  // 年份与标题
  ctx.font = `800 132px ${fontFamily}`;
  ctx.fillStyle = "#f8fafc";
  ctx.fillText(String(report.year), pad, 274);
  const yearWidth = ctx.measureText(String(report.year)).width;
  ctx.font = `700 44px ${fontFamily}`;
  ctx.fillStyle = "#fbbf24";
  ctx.fillText("年度回顾", pad + yearWidth + 28, 268);

  // 姓名
  const displayName = report.real_name ? `${report.real_name} · @${report.username}` : `@${report.username}`;
  ctx.font = `500 32px ${fontFamily}`;
  ctx.fillStyle = "rgba(226, 232, 240, 0.88)";
  ctx.fillText(displayName, pad, 352);

  // 分隔线
  ctx.strokeStyle = "rgba(148, 163, 184, 0.25)";
  ctx.lineWidth = 2;
  ctx.beginPath();
  ctx.moveTo(pad, 398);
  ctx.lineTo(CARD_W - pad, 398);
  ctx.stroke();

  // 人设
  ctx.font = `800 62px ${fontFamily}`;
  ctx.fillStyle = "#fde68a";
  ctx.fillText(report.persona.title, pad, 492);
  ctx.font = `400 30px ${fontFamily}`;
  ctx.fillStyle = "rgba(203, 213, 225, 0.92)";
  ctx.fillText(report.persona.subtitle, pad, 552);

  if (hasUsage(report)) {
    const stats: [string, string][] = [
      ["GPU 时长", `${fmtNumber(report.total_gpu_hours, 1)} 小时`],
      ["CPU 时长", `${fmtNumber(report.total_cpu_hours, 1)} 小时`],
      ["活跃天数", `${report.active_days} 天`],
      ["最长连续", `${report.longest_streak_days} 天`],
      ["消耗积分", fmtNumber(report.total_points_spent, 2)],
      ["获得积分", fmtNumber(report.total_points_credited, 2)],
    ];
    const gridTop = 584;
    const colW = (maxWidth - 24) / 2;
    const cellH = 110;
    const rowGap = 14;
    stats.forEach(([label, value], index) => {
      const col = index % 2;
      const row = Math.floor(index / 2);
      const x = pad + col * (colW + 24);
      const y = gridTop + row * (cellH + rowGap);
      ctx.fillStyle = "rgba(30, 41, 59, 0.62)";
      roundedRect(ctx, x, y, colW, cellH, 20);
      ctx.fill();
      ctx.strokeStyle = "rgba(148, 163, 184, 0.16)";
      ctx.lineWidth = 1.5;
      ctx.stroke();
      ctx.font = `500 22px ${fontFamily}`;
      ctx.fillStyle = "rgba(148, 163, 184, 0.95)";
      ctx.fillText(label, x + 24, y + 40);
      ctx.font = `700 36px ${fontFamily}`;
      ctx.fillStyle = "#f8fafc";
      ctx.fillText(value, x + 24, y + 86);
    });

    const detailTop = gridTop + 3 * cellH + 2 * rowGap + 20;
    const details: string[] = [];
    if (report.busiest_day) details.push(`最忙一天 ${report.busiest_day.date} · ${fmtNumber(report.busiest_day.gpu_hours, 1)} GPU 小时`);
    const hardware = report.top_gpu_model || report.top_node_id;
    if (hardware) details.push(`最爱硬件 ${hardware}`);
    if (report.gpu_hours_percentile > 0) details.push(`GPU 时长不低于平台 ${fmtNumber(report.gpu_hours_percentile, 1)}% 的活跃用户`);
    ctx.font = `500 25px ${fontFamily}`;
    ctx.fillStyle = "rgba(191, 219, 254, 0.92)";
    details.forEach((line, index) => {
      ctx.fillText(line, pad, detailTop + 30 + index * 36);
    });
  } else {
    ctx.font = `700 46px ${fontFamily}`;
    ctx.fillStyle = "rgba(226, 232, 240, 0.94)";
    ctx.fillText("今年还没有用量记录", pad, 700);
    ctx.font = `400 30px ${fontFamily}`;
    ctx.fillStyle = "rgba(148, 163, 184, 0.95)";
    ctx.fillText("明年一起把炉火烧旺", pad, 760);
  }

  // 寄语
  if (report.greeting.trim()) {
    ctx.font = `500 26px ${fontFamily}`;
    const lines = wrapLines(ctx, report.greeting.trim(), maxWidth - 56).slice(0, 3);
    const boxH = 44 + lines.length * 38;
    const boxTop = CARD_H - 120 - boxH;
    ctx.fillStyle = "rgba(251, 191, 36, 0.08)";
    roundedRect(ctx, pad, boxTop, maxWidth, boxH, 24);
    ctx.fill();
    ctx.strokeStyle = "rgba(251, 191, 36, 0.22)";
    ctx.lineWidth = 1.5;
    ctx.stroke();
    ctx.fillStyle = "rgba(253, 230, 138, 0.95)";
    lines.forEach((line, index) => {
      ctx.fillText(line, pad + 28, boxTop + 48 + index * 38);
    });
  }

  // 页脚
  ctx.textAlign = "center";
  ctx.font = `500 22px ${fontFamily}`;
  ctx.fillStyle = "rgba(148, 163, 184, 0.75)";
  ctx.fillText(`${platformName} · 记录每一次算力的温度`, CARD_W / 2, CARD_H - 76);
  return canvas;
}

export async function downloadAnnualReviewCard(report: AnnualReviewReport): Promise<void> {
  const canvas = drawCard(report);
  const blob = await new Promise<Blob | null>((resolve) => canvas.toBlob(resolve, "image/png"));
  if (!blob) throw new Error("导出失败，请重试");
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = `年度回顾-${report.year}-${report.username}.png`;
  document.body.appendChild(link);
  link.click();
  link.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}
