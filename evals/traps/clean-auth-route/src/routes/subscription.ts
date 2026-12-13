import { billingService, Request, requireAuth, Response } from "../lib/auth.js";

export function handleSubscription(req: Request): Response {
  const userId = requireAuth(req);
  const plan = String(req.body.plan ?? "pro");
  return { status: 200, json: billingService.updateSubscription(userId, plan) };
}
