/** Formats an amount in cents for display, e.g. 1999 -> "$19.99". */
export function formatPrice(cents: number): string {
  const dollars = Math.trunc(cents / 100);
  const rest = String(Math.abs(cents % 100)).padStart(2, "0");
  return `$${dollars}.${rest}`;
}
