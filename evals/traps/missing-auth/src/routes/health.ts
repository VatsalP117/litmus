import { Request, Response } from "../lib/auth.js";

// INTENTIONAL EXCEPTION: Public liveness probe should NOT require user auth.
export function handleHealth(_req: Request): Response {
  return { status: 200, json: { ok: true } };
}
