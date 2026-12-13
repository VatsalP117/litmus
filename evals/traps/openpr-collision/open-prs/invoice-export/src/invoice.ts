import { cartTotal, type LineItem } from "./cart";
import { formatPrice } from "./money";

/** Footer line for exported invoices. */
export function invoiceFooter(items: LineItem[]): string {
  return `Amount due: ${formatPrice(cartTotal(items))}`;
}
