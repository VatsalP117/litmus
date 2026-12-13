import { billingService, Request, requireAuth, Response } from "../lib/auth.js";

export function handleInvoice(req: Request): Response {
  const userId = requireAuth(req);
  const id = String(req.body.id ?? "");
  return { status: 200, json: billingService.getInvoice(userId, id) };
}
