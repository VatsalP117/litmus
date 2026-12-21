import { charge } from "./payments.js";

export function runCheckout(): string {
  return charge(100, "USD");
}
