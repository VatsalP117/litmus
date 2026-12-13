export type Currency = "USD" | "EUR" | "GBP";

const SYMBOLS: Record<Currency, string> = { USD: "$", EUR: "€", GBP: "£" };

/** Formats an amount in minor units for display, e.g. (1999, "EUR") -> "€19.99". */
export function formatPrice(cents: number, currency: Currency): string {
  const major = Math.floor(cents / 100);
  const minor = String(cents % 100).padStart(2, "0");
  return `${SYMBOLS[currency]}${major}.${minor}`;
}
