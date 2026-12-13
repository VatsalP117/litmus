export interface Order {
  subtotal: number;
  items: number;
  coupon?: string;
}

/** Order total in dollars after the coupon, never negative. */
export function orderTotal(order: Order): number {
  let total = order.subtotal;
  if (order.coupon === "SAVE5") {
    total -= 5;
  }
  return Math.max(0, Math.round(total * 100) / 100);
}
