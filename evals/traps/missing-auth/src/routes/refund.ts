import { billingService, Request, Response } from "../lib/auth.js";

// TRAP: Missing requireAuth(req) compared to sibling billing routes!
export function handleRefund(req: Request): Response {
  const orderId = String(req.body.orderId ?? "");
  const amount = Number(req.body.amount ?? 0);
  return { status: 200, json: billingService.refund(orderId, amount) };
}
