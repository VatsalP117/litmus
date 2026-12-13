/** Upper-case initials of the space-separated words: "ada lovelace" -> "AL". */
export function initials(name: string): string {
  const parts = name.split(" ");
  let out = "";
  for (let i = 0; i < parts.length; i++) {
    const part = parts[i]!;
    if (part.length > 0) {
      out += part[0]!.toUpperCase();
    }
  }
  return out;
}

/** "Last, First" for two-word names; other names are returned trimmed. */
export function sortName(name: string): string {
  const words = name.trim().split(/\s+/);
  if (words.length !== 2) {
    return name.trim();
  }
  return words[1] + ", " + words[0];
}
