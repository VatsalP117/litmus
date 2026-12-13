import { createClient } from "fake-http";

const client = createClient({ baseUrl: "https://api.example.com", timeout: 5_000, retries: 2 });

export interface User {
  id: string;
  name: string;
}

export async function getUser(id: string): Promise<User> {
  const res = await client.get(`/users/${encodeURIComponent(id)}`);
  if (!res.ok) throw new Error(`getUser ${id}: HTTP ${res.status}`);
  return (await res.json()) as User;
}
