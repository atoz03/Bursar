// "NVIDIA GeForce RTX 3090" → "RTX 3090": the vendor prefix only costs width in narrow cells.
export function shortGPUModel(model?: string | null): string {
  return String(model || "").replace(/^NVIDIA\s+/i, "").replace(/^GeForce\s+/i, "").trim();
}
