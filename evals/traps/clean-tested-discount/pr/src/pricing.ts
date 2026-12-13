export interface Order {
  subtotal: number;
  items: number;
  coupon?: string;
}

/** Order total in dollars: 10% off orders of $100 or more, then the coupon; never negative. */
export function orderTotal(order: Order): number {
  let total = order.subtotal;
  if (total >= 100) {
    total = total * 0.9;
  }
  if (order.coupon === "SAVE5") {
    total -= 5;
  }
  return Math.max(0, Math.round(total * 100) / 100);
}
