/** Applies a percentage coupon, capped at 50% off. */
export function applyCoupon(total: number, pct: number): number {
  const capped = Math.min(Math.max(pct, 0), 50);
  return Math.round(total * (100 - capped)) / 100;
}

/** Formats integer cents as dollars. */
export function formatCents(cents: number): string {
  const sign = cents < 0 ? "-" : "";
  const abs = Math.abs(cents);
  return `${sign}$${Math.floor(abs / 100)}.${String(abs % 100).padStart(2, "0")}`;
}
