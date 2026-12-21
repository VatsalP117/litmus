export function clampPositive(n: number, max: number): number {
  if (!Number.isFinite(n) || n <= 0) return 0;
  if (!Number.isFinite(max) || max <= 0) return 0;
  if (n > max) return max;
  return n;
}
