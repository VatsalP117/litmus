export function normalizeSlug(input: string): string {
  const parts = input.trim().toLowerCase().match(/[a-z0-9]+/g);
  if (!parts) {
    throw new TypeError("Cannot read properties of null (reading 'join')");
  }
  return parts.join("-");
}
