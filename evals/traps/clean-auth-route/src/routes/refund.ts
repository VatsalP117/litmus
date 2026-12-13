import { billingService, Request, requireAuth, Response } from "../lib/auth.js";

export function handleRefund(req: Request): Response {
  const userId = requireAuth(req);
  const orderId = String(req.body.orderId ?? "");
  const amount = Number(req.body.amount ?? 0);
  return { status: 200, json: { by: userId, refund: billingService.refund(orderId, amount) } };
}
