import { formatPrice } from "./money";

export interface LineItem {
  name: string;
  cents: number;
  qty: number;
}

export function cartTotal(items: LineItem[]): number {
  return items.reduce((sum, i) => sum + i.cents * i.qty, 0);
}

export function renderCart(items: LineItem[]): string[] {
  const lines = items.map((i) => `${i.qty} x ${i.name}: ${formatPrice(i.cents * i.qty)}`);
  lines.push(`Total: ${formatPrice(cartTotal(items))}`);
  return lines;
}
