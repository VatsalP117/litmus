export function applyDiscount(amount: number): number {
  if (amount <= 0) {
    return 0;
  }
  if (amount > 100) {
    return amount * 0.8;
  }
  return amount;
}
