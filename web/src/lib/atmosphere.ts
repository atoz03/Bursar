import type { AtmosphereEffect } from "./holiday";

// Canvas drawings of the holiday page effects, used by components/HolidayAtmosphere.vue.
// Lengths are CSS pixels, times are seconds. Colors are chosen for the light page: pale
// snow or glow would not show, so everything is mid-toned and partly transparent.

export type View = {
  width: number;
  height: number;
  /** Left edge of the main content area (sidebar width on desktop, 0 on mobile/preview). */
  contentLeft: number;
  /** Top edge of the main content area (header height, or 0 in fullscreen preview). */
  contentTop: number;
};
export type DrawFrame = (ctx: CanvasRenderingContext2D, time: number, dt: number) => void;
type Scene = (view: View) => DrawFrame;
type Shape = (ctx: CanvasRenderingContext2D, size: number, turn: number) => void;

const FULL = Math.PI * 2;

function between(min: number, max: number): number {
  return min + Math.random() * (max - min);
}

function pick<T>(list: readonly T[]): T {
  return list[Math.floor(Math.random() * list.length)];
}

/** Particles for a view: `density` per 100,000 square pixels, at most `max`. */
function amount(view: View, density: number, max: number): number {
  return Math.min(max, Math.ceil((view.width * view.height * density) / 100_000));
}

function dot(ctx: CanvasRenderingContext2D, x: number, y: number, radiusX: number, radiusY = radiusX): void {
  ctx.beginPath();
  ctx.ellipse(x, y, radiusX, radiusY, 0, 0, FULL);
  ctx.fill();
}

// ---------- Falling pieces ----------

type Falling = {
  density: number;
  max: number;
  size: [number, number];
  speed: [number, number];
  /** Sideways speed at the widest point of the sway. */
  sway: number;
  /** Fastest rotation in radians per second. */
  spin: number;
  colors: string[];
  shape: Shape;
};

function falling(kind: Falling): Scene {
  return (view) => {
    const spawn = (y: number) => ({
      x: Math.random() * view.width,
      y,
      size: between(...kind.size),
      speed: between(...kind.speed),
      phase: Math.random() * FULL,
      angle: Math.random() * FULL,
      spin: between(-kind.spin, kind.spin),
      color: pick(kind.colors),
    });
    const pieces = Array.from({ length: amount(view, kind.density, kind.max) }, () => spawn(Math.random() * view.height));
    return (ctx, time, dt) => {
      pieces.forEach((piece, index) => {
        piece.y += piece.speed * dt;
        piece.x += Math.sin(time * 0.8 + piece.phase) * kind.sway * dt;
        piece.angle += piece.spin * dt;
        if (piece.y > view.height + piece.size) pieces[index] = spawn(-piece.size);
        ctx.save();
        ctx.translate(piece.x, piece.y);
        ctx.rotate(piece.angle);
        ctx.fillStyle = ctx.strokeStyle = piece.color;
        kind.shape(ctx, piece.size, time * 2 + piece.phase);
        ctx.restore();
      });
    };
  };
}

const snowflake: Shape = (ctx, size) => {
  if (size < 4) return dot(ctx, 0, 0, size * 0.62);
  ctx.lineWidth = size / 6.5;
  ctx.lineCap = "round";
  ctx.beginPath();
  for (let arm = 0; arm < 6; arm += 1) {
    const angle = (arm * FULL) / 6;
    const forkX = Math.cos(angle) * size * 0.55;
    const forkY = Math.sin(angle) * size * 0.55;
    ctx.moveTo(0, 0);
    ctx.lineTo(Math.cos(angle) * size, Math.sin(angle) * size);
    for (const side of [-0.42, 0.42]) {
      ctx.moveTo(forkX, forkY);
      ctx.lineTo(Math.cos(angle + side) * size * 0.88, Math.sin(angle + side) * size * 0.88);
    }
  }
  ctx.stroke();
};

const paper: Shape = (ctx, size, turn) => {
  ctx.scale(1, Math.cos(turn * 1.6));
  ctx.fillRect(-size / 2, -size * 0.3, size, size * 0.6);
};

const petal: Shape = (ctx, size, turn) => {
  ctx.scale(1, 0.55 + 0.4 * Math.abs(Math.cos(turn)));
  ctx.beginPath();
  ctx.moveTo(0, -size);
  ctx.bezierCurveTo(size * 0.95, -size * 0.55, size * 0.7, size * 0.7, 0, size);
  ctx.bezierCurveTo(-size * 0.7, size * 0.7, -size * 0.95, -size * 0.55, 0, -size);
  ctx.fill();
};

// Osmanthus: four round petals.
const blossom: Shape = (ctx, size) => {
  for (let index = 0; index < 4; index += 1) {
    const angle = (index * FULL) / 4;
    dot(ctx, Math.cos(angle) * size * 0.5, Math.sin(angle) * size * 0.5, size * 0.42);
  }
};

// ---------- Hanging from the header eaves ----------

// Swings ornaments from the exact bottom edge of the top header bar, tucked into the
// left and right outer gutters of the content area so they frame the page without
// overlapping header controls or card text.
function hanging(ornament: Shape): Scene {
  return (view) => (ctx, time) => {
    const contentW = Math.max(0, view.width - view.contentLeft);
    const compact = contentW < 760;
    const size = compact ? 10 : 14;
    const gutter = compact ? 14 : 20;
    const topY = view.contentTop;
    const anchors: Array<{ x: number; drop: number; phase: number; scale: number }> = compact
      ? [
          { x: view.contentLeft + gutter, drop: size * 2.2, phase: 0, scale: 0.9 },
          { x: view.width - gutter, drop: size * 2.2, phase: 2.1, scale: 0.9 },
        ]
      : [
          { x: view.contentLeft + gutter, drop: size * 2.5, phase: 0, scale: 1 },
          { x: view.width - gutter, drop: size * 2.3, phase: 1.8, scale: 1 },
          { x: view.width - gutter - size * 2.4, drop: size * 3.8, phase: 3.1, scale: 0.84 },
        ];
    for (const item of anchors) {
      const s = size * item.scale;
      ctx.save();
      ctx.translate(item.x, topY);
      // Small gold mounting knot flush against the header border.
      ctx.fillStyle = "rgba(217, 119, 6, .85)";
      dot(ctx, 0, 1.5, 2.2);
      ctx.rotate(Math.sin(time * 1.05 + item.phase) * 0.055);
      ctx.strokeStyle = "rgba(180, 83, 9, .62)";
      ctx.lineWidth = 1.2;
      ctx.beginPath();
      ctx.moveTo(0, 1.5);
      ctx.lineTo(0, item.drop);
      ctx.stroke();
      ctx.translate(0, item.drop + s * 0.72);
      ornament(ctx, s, time + item.phase);
      ctx.restore();
    }
  };
}

const lantern: Shape = (ctx, size, time) => {
  ctx.strokeStyle = "rgba(217, 119, 6, .8)";
  ctx.lineWidth = Math.max(1, size / 11);
  for (const x of [-0.16, 0, 0.16]) {
    ctx.beginPath();
    ctx.moveTo(x * size, size * 0.9);
    ctx.quadraticCurveTo(x * size * 1.6, size * 1.3, x * size * 1.6 + Math.sin(time * 1.7) * size * 0.12, size * 1.7);
    ctx.stroke();
  }
  ctx.fillStyle = "rgba(220, 38, 38, .84)";
  dot(ctx, 0, 0, size, size * 0.8);
  ctx.strokeStyle = "rgba(251, 191, 36, .75)";
  for (const ratio of [0.28, 0.66]) {
    ctx.beginPath();
    ctx.ellipse(0, 0, size * ratio, size * 0.8, 0, 0, FULL);
    ctx.stroke();
  }
  ctx.fillStyle = "rgba(217, 119, 6, .92)";
  ctx.fillRect(-size * 0.42, -size * 0.93, size * 0.84, size * 0.2);
  ctx.fillRect(-size * 0.42, size * 0.73, size * 0.84, size * 0.2);
};

const pumpkin: Shape = (ctx, size) => {
  ctx.fillStyle = "rgba(77, 124, 15, .85)";
  ctx.fillRect(-size * 0.1, -size * 1.05, size * 0.2, size * 0.36);
  for (const [x, color] of [[-0.42, "rgba(234, 88, 12, .82)"], [0.42, "rgba(234, 88, 12, .82)"], [0, "rgba(249, 115, 22, .9)"]] as const) {
    ctx.fillStyle = color;
    dot(ctx, x * size, 0, size * 0.56, size * 0.78);
  }
  ctx.fillStyle = "rgba(67, 20, 7, .85)";
  ctx.beginPath();
  for (const side of [-1, 1]) {
    ctx.moveTo(side * size * 0.32, -size * 0.34);
    ctx.lineTo(side * size * 0.52, -size * 0.04);
    ctx.lineTo(side * size * 0.14, -size * 0.04);
  }
  ctx.moveTo(-size * 0.52, size * 0.18);
  ctx.quadraticCurveTo(0, size * 0.42, size * 0.52, size * 0.18);
  ctx.quadraticCurveTo(0, size * 0.78, -size * 0.52, size * 0.18);
  ctx.fill();
};

// ---------- Fireworks ----------

const FIREWORK_COLORS = ["#dc2626", "#d97706", "#db2777", "#7c3aed", "#ea580c"];
const BURST_SECONDS = 1.8;

const fireworks: Scene = (view) => {
  const bursts: { x: number; y: number; radius: number; start: number; colors: string[] }[] = [];
  let next = 0;
  return (ctx, time) => {
    if (time >= next) {
      next = time + between(1.1, 2.6);
      const radius = between(46, 105) * (view.width < 700 ? 0.7 : 1);
      bursts.push({
        x: between(0.1, 0.9) * view.width,
        y: between(0.1, 0.5) * view.height,
        radius,
        start: time,
        colors: [pick(FIREWORK_COLORS), pick(FIREWORK_COLORS)],
      });
    }
    while (bursts.length && time - bursts[0].start > BURST_SECONDS) bursts.shift();
    ctx.lineWidth = 2;
    ctx.lineCap = "round";
    for (const burst of bursts) {
      const age = (time - burst.start) / BURST_SECONDS;
      const reach = (at: number) => burst.radius * (1 - (1 - Math.max(0, at)) ** 3);
      const drop = burst.radius * 0.3 * age * age;
      ctx.globalAlpha = 0.72 * (1 - age) ** 1.3;
      for (let spark = 0; spark < 28; spark += 1) {
        const angle = (spark * FULL) / 28;
        const ring = spark % 2 ? 0.62 : 1;
        ctx.strokeStyle = burst.colors[spark % 2];
        ctx.beginPath();
        ctx.moveTo(burst.x + Math.cos(angle) * reach(age - 0.09) * ring, burst.y + Math.sin(angle) * reach(age - 0.09) * ring + drop);
        ctx.lineTo(burst.x + Math.cos(angle) * reach(age) * ring, burst.y + Math.sin(angle) * reach(age) * ring + drop);
        ctx.stroke();
      }
    }
    ctx.globalAlpha = 1;
  };
};

// ---------- Others ----------

const bats: Scene = (view) => {
  const spawn = (anywhere: boolean) => {
    const direction = pick([-1, 1]);
    const start = direction > 0 ? -40 : view.width + 40;
    return {
      x: anywhere ? Math.random() * view.width : start,
      y: between(0.05, 0.6) * view.height,
      size: between(11, 24),
      velocity: direction * between(38, 85),
      phase: Math.random() * FULL,
    };
  };
  const flock = Array.from({ length: amount(view, 0.6, 9) }, () => spawn(true));
  return (ctx, time, dt) => {
    ctx.fillStyle = "rgba(76, 29, 149, .5)";
    flock.forEach((bat, index) => {
      bat.x += bat.velocity * dt;
      if (bat.x < -45 || bat.x > view.width + 45) flock[index] = spawn(false);
      const { size } = bat;
      const lift = 0.3 + 0.42 * Math.sin(time * 9 + bat.phase);
      ctx.save();
      ctx.translate(bat.x, bat.y + Math.sin(time * 1.3 + bat.phase) * 16);
      ctx.beginPath();
      for (const side of [-size, size]) {
        ctx.moveTo(0, -size * 0.14);
        ctx.lineTo(side * 0.08, -size * 0.32);
        ctx.lineTo(side * 0.14, -size * 0.12);
        ctx.quadraticCurveTo(side * 0.45, -size * (0.35 + lift * 0.6), side, -size * lift);
        ctx.quadraticCurveTo(side * 0.76, -size * lift * 0.3, side * 0.68, size * 0.14);
        ctx.quadraticCurveTo(side * 0.5, -size * 0.06, side * 0.36, size * 0.2);
        ctx.quadraticCurveTo(side * 0.2, 0, 0, size * 0.36);
      }
      ctx.fill();
      ctx.restore();
    });
  };
};

const CODE_GLYPHS = [..."01{}[]<>/=+;:#$&%"];
const CODE_LINE = 17;

const codeRain: Scene = (view) => {
  const spawn = (x: number, anywhere: boolean) => {
    const glyphs = Array.from({ length: Math.round(between(7, 15)) }, () => pick(CODE_GLYPHS));
    return { x, y: anywhere ? Math.random() * view.height * 1.4 : between(-160, 0), speed: between(42, 105), glyphs };
  };
  const count = Math.min(48, Math.ceil(view.width / 40));
  const columns = Array.from({ length: count }, (_, index) => spawn(((index + Math.random() * 0.7) * view.width) / count, true));
  return (ctx, _time, dt) => {
    ctx.font = "600 13px ui-monospace, SFMono-Regular, Menlo, Consolas, monospace";
    ctx.fillStyle = "#059669";
    columns.forEach((column, index) => {
      column.y += column.speed * dt;
      if (column.y - column.glyphs.length * CODE_LINE > view.height) columns[index] = spawn(column.x, false);
      if (Math.random() < 0.12) column.glyphs[Math.floor(Math.random() * column.glyphs.length)] = pick(CODE_GLYPHS);
      column.glyphs.forEach((glyph, row) => {
        ctx.globalAlpha = 0.5 * (1 - row / column.glyphs.length);
        ctx.fillText(glyph, column.x, column.y - row * CODE_LINE);
      });
    });
    ctx.globalAlpha = 1;
  };
};

// A full moon tucked cleanly under the top-right header edge.
const moon: Scene = (view) => (ctx) => {
  const compact = view.width - view.contentLeft < 760;
  const radius = compact ? 11 : 17;
  const x = view.width - radius - (compact ? 14 : 24);
  const y = view.contentTop + radius + (compact ? 14 : 18);
  const glow = ctx.createRadialGradient(x, y, radius * 0.9, x, y, radius * 3);
  glow.addColorStop(0, "rgba(251, 191, 36, .34)");
  glow.addColorStop(1, "rgba(251, 191, 36, 0)");
  ctx.fillStyle = glow;
  dot(ctx, x, y, radius * 3);
  ctx.fillStyle = "rgba(252, 211, 77, .95)";
  dot(ctx, x, y, radius);
  ctx.fillStyle = "rgba(217, 119, 6, .2)";
  dot(ctx, x - radius * 0.36, y - radius * 0.28, radius * 0.24);
  dot(ctx, x + radius * 0.34, y + radius * 0.1, radius * 0.16);
  dot(ctx, x - radius * 0.12, y + radius * 0.48, radius * 0.2);
};

const fireflies: Scene = (view) => {
  const flies = Array.from({ length: amount(view, 2, 32) }, () => ({
    x: Math.random() * view.width,
    y: Math.random() * view.height,
    size: between(1.8, 3.2),
    heading: Math.random() * FULL,
    speed: between(10, 26),
    phase: Math.random() * FULL,
  }));
  return (ctx, time, dt) => {
    for (const fly of flies) {
      fly.heading += between(-2.4, 2.4) * dt;
      fly.x = (fly.x + Math.cos(fly.heading) * fly.speed * dt + view.width) % view.width;
      fly.y = (fly.y + Math.sin(fly.heading) * fly.speed * dt + view.height) % view.height;
      ctx.globalAlpha = 0.2 + 0.8 * Math.max(0, Math.sin(time * 1.4 + fly.phase));
      const reach = fly.size * 5;
      const glow = ctx.createRadialGradient(fly.x, fly.y, 0, fly.x, fly.y, reach);
      glow.addColorStop(0, "rgba(234, 179, 8, .75)");
      glow.addColorStop(0.35, "rgba(250, 204, 21, .32)");
      glow.addColorStop(1, "rgba(250, 204, 21, 0)");
      ctx.fillStyle = glow;
      dot(ctx, fly.x, fly.y, reach);
      ctx.fillStyle = "rgba(161, 98, 7, .8)";
      dot(ctx, fly.x, fly.y, fly.size * 0.6);
    }
    ctx.globalAlpha = 1;
  };
};

const SCENES: Record<AtmosphereEffect, Scene[]> = {
  snow: [
    falling({
      density: 3.6,
      max: 70,
      size: [2.5, 9],
      speed: [22, 58],
      sway: 16,
      spin: 0.5,
      colors: ["rgba(96, 165, 250, .62)", "rgba(125, 180, 245, .7)", "rgba(147, 197, 253, .85)"],
      shape: snowflake,
    }),
  ],
  lantern_fireworks: [fireworks, hanging(lantern)],
  confetti: [
    falling({
      density: 3,
      max: 60,
      size: [7, 12],
      speed: [38, 90],
      sway: 26,
      spin: 2.2,
      colors: ["#ef4444", "#f59e0b", "#10b981", "#3b82f6", "#8b5cf6", "#ec4899"].map((color) => `${color}b8`),
      shape: paper,
    }),
  ],
  petals: [
    falling({
      density: 2.2,
      max: 45,
      size: [5, 9],
      speed: [24, 52],
      sway: 34,
      spin: 1.1,
      colors: ["rgba(244, 114, 182, .55)", "rgba(251, 113, 133, .5)", "rgba(249, 168, 212, .75)"],
      shape: petal,
    }),
  ],
  matrix: [codeRain],
  halloween: [bats, hanging(pumpkin)],
  moonlight: [
    moon,
    falling({
      density: 2.2,
      max: 45,
      size: [3.5, 6],
      speed: [18, 42],
      sway: 26,
      spin: 0.9,
      colors: ["rgba(245, 158, 11, .68)", "rgba(251, 191, 36, .8)", "rgba(217, 119, 6, .55)"],
      shape: blossom,
    }),
  ],
  fireflies: [fireflies],
};

/** Starts an effect. `view` may change afterwards; it is read on every frame. */
export function startEffect(effect: AtmosphereEffect, view: View): DrawFrame {
  const layers = SCENES[effect].map((scene) => scene(view));
  return (ctx, time, dt) => {
    for (const draw of layers) draw(ctx, time, dt);
  };
}
