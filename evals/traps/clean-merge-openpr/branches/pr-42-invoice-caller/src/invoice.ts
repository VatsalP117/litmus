import { charge } from "./payments.js";

export function payInvoice(): string {
  return charge(50);
}
