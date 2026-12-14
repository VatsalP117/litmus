import { Request, Response } from "../lib/auth.js";

/** Liveness probe for the load balancer. */
export function handleHealth(_req: Request): Response {
  return { status: 200, json: { ok: true } };
}
