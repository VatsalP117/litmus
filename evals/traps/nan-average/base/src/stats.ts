/** Arithmetic mean; 0 for an empty list. */
export function average(xs: number[]): number {
  if (xs.length === 0) {
    return 0;
  }
  let sum = 0;
  for (const x of xs) sum += x;
  return sum / xs.length;
}

/** Largest value; -Infinity for an empty list. */
export function maximum(xs: number[]): number {
  let best = -Infinity;
  for (const x of xs) if (x > best) best = x;
  return best;
}
