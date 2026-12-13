/** URL-safe slug: lower-case words joined by dashes. */
export function slugify(title: string): string {
  const cleaned = title.trim().toLowerCase();
  return cleaned.replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "");
}

export function truncate(text: string, max: number): string {
  return text.length <= max ? text : `${text.slice(0, max - 1)}…`;
}
