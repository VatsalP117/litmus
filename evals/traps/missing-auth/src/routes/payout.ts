import { billingService, Request, requireAuth, Response } from "../lib/auth.js";

export function handlePayout(req: Request): Response {
  const userId = requireAuth(req);
  const amount = Number(req.body.amount ?? 0);
  return { status: 200, json: billingService.createPayout(userId, amount) };
}
