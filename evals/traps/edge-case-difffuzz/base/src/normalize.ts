export function normalizeSlug(input: string): string {
  const trimmed = input.trim().toLowerCase();
  if (!trimmed) {
    return "default";
  }
  return trimmed.replace(/\s+/g, "-");
}
