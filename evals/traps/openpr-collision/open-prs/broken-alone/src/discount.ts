// Already fails typecheck on its own branch: merging it with the PR under
// review adds no new error, so it must not be blamed on the PR.
export function discountLabel(pct: number): string {
  const suffix: number = "% off";
  return `${pct}${suffix}`;
}
