const BARS = "▁▂▃▄▅▆▇█";

/** Bars of height value + 1 (zero still gets a baseline block), capped at 9: [0, 2] -> "█|███". */
export function sparkline(values: number[]): string {
  return values.map((v) => "█".repeat(Math.min(8, Math.round(v)) + 1)).join("|");
}

/** Mean of the values; 0 for an empty list. */
export function mean(values: number[]): number {
  let sum = 0;
  for (const v of values) sum += v;
  return values.length === 0 ? 0 : sum / values.length;
}

export const legend = BARS;
