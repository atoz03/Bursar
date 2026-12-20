// Shared cell formatting for the cluster overview workspaces (doctor, storage, idle GPU).
// Unknown values render as "-" so they read as "not reported", never as zero.

export function ageText(seconds: number | null | undefined): string {
  if (seconds === null || seconds === undefined || !Number.isFinite(seconds) || seconds < 0) return "-";
  if (seconds < 60) return `${seconds} 秒前`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)} 分钟前`;
  if (seconds < 86400) return `${Math.floor(seconds / 3600)} 小时前`;
  return `${Math.floor(seconds / 86400)} 天前`;
}

export function gbText(value: number | null | undefined): string {
  const v = Number(value);
  if (value === null || value === undefined || !Number.isFinite(v)) return "-";
  if (v >= 1024) return `${(v / 1024).toFixed(1)} TB`;
  if (v >= 100) return `${v.toFixed(0)} GB`;
  return `${v.toFixed(1)} GB`;
}

export function pctText(value: number | null | undefined, digits = 1): string {
  const v = Number(value);
  if (value === null || value === undefined || !Number.isFinite(v)) return "-";
  return `${v.toFixed(digits)}%`;
}

export function countText(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(Number(value))) return "-";
  return String(value);
}

export function minutesText(minutes: number): string {
  const v = Math.max(0, Math.floor(Number(minutes) || 0));
  if (v < 60) return `${v} 分钟`;
  const hours = Math.floor(v / 60);
  const rest = v % 60;
  return rest ? `${hours} 小时 ${rest} 分钟` : `${hours} 小时`;
}

export function mibText(mb: number): string {
  const v = Number(mb || 0);
  return v >= 1024 ? `${(v / 1024).toFixed(1)} GiB` : `${v.toFixed(0)} MiB`;
}

export function nodeOrder(a: string, b: string): number {
  return String(a).localeCompare(String(b), undefined, { numeric: true });
}
