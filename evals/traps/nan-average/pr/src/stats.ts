/** Arithmetic mean; 0 for an empty list. */
export function average(xs: number[]): number {
  return xs.reduce((sum, x) => sum + x, 0) / xs.length;
}

/** Largest value; -Infinity for an empty list. */
export function maximum(xs: number[]): number {
  return xs.reduce((best, x) => (x > best ? x : best), -Infinity);
}
