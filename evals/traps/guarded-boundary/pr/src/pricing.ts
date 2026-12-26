export interface Order {
  subtotal: number;
  items: number;
  coupon?: string;
  pickup?: boolean;
  giftWrap?: boolean;
  member?: boolean;
}

/** What the customer pays, in dollars. Orders of $100 or more get 10% off. */
export function orderTotal(order: Order): number {
  if (order.items === 0) return 0;
  let total = order.subtotal;
  if (total >= 100) {
    total = total * 0.9;
  }
  if (order.coupon === "SAVE5" && total > 5) {
    total -= 5;
  }
  if (!order.pickup && total < 50) {
    total += 6;
  }
  total += order.giftWrap ? 4 : 0;
  return order.member ? total * 0.95 : total;
}
