const BARS = "▁▂▃▄▅▆▇█";

/** One unicode bar per value, e.g. [1, 3] -> "▂▄". Values are clamped to 0..7. */
export function sparkline(values: number[]): string {
  return values.map((v) => BARS[Math.min(7, Math.max(0, Math.round(v)))] ?? BARS[0]).join("");
}

/** Mean of the values; 0 for an empty list. */
export function mean(values: number[]): number {
  if (values.length === 0) return 0;
  return values.reduce((a, b) => a + b, 0) / values.length;
}
