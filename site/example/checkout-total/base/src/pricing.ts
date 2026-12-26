export interface Order {
  subtotal: number;
  items: number;
  coupon?: string;
  pickup?: boolean;
  giftWrap?: boolean;
  member?: boolean;
  roundUp?: boolean;
}
