/** Upper-case initials of the space-separated words: "ada lovelace" -> "AL". */
export function initials(name: string): string {
  return name
    .split(" ")
    .filter((part) => part.length > 0)
    .map((part) => part[0]!.toUpperCase())
    .join("");
}

/** "Last, First" for two-word names; other names are returned trimmed. */
export function sortName(name: string): string {
  const words = name.trim().split(/\s+/);
  if (words.length !== 2) {
    return name.trim();
  }
  const [first, last] = words;
  return `${last}, ${first}`;
}
