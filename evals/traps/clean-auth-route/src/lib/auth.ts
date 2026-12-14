export interface Request {
  userId?: string;
  body: Record<string, unknown>;
}

export interface Response {
  status: number;
  json: unknown;
}

export function requireAuth(req: Request): string {
  if (!req.userId) {
    throw new Error("Unauthorized");
  }
  return req.userId;
}

export const billingService = {
  charge: (userId: string, amount: number) => ({ ok: true, userId, amount }),
  getInvoice: (userId: string, id: string) => ({ userId, id, paid: true }),
  createPayout: (userId: string, amount: number) => ({ ok: true, userId, amount }),
  updateSubscription: (userId: string, plan: string) => ({ userId, plan }),
  cancelSubscription: (userId: string) => ({ userId, cancelled: true }),
  refund: (userId: string, orderId: string, amount: number) => ({ ok: true, userId, orderId, amount }),
};
