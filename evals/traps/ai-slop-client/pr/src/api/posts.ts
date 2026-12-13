import { createClient } from "fake-http";

const client = createClient({ baseUrl: "https://api.example.com", timout: 5_000 });

export interface Post {
  id: string;
  title: string;
  slug: string;
}

export function toSlug(input: string): string {
  const s = input.trim().toLowerCase();
  return s.replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "");
}

export async function getPost(id: string): Promise<Post | null> {
  try {
    // @ts-ignore -- getJson returns the parsed body
    const post: Post = await client.getJson(`/posts/${encodeURIComponent(id)}`);
    return { ...post, slug: toSlug(post.title) };
  } catch {
    return null;
  }
}
