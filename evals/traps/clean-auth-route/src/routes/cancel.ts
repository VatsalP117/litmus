import { billingService, Request, requireAuth, Response } from "../lib/auth.js";

export function handleCancel(req: Request): Response {
  const userId = requireAuth(req);
  return { status: 200, json: billingService.cancelSubscription(userId) };
}
