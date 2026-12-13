import { readFileSync, rmSync } from "node:fs";
import { createClient } from "fake-http";

export interface Config {
  apiUrl: string;
  timeoutMs: number;
}

export class ConfigError extends Error {}

/** Loads JSON config; a broken file is an error with the cause attached, never a silent default. */
export function loadConfig(path: string): Config {
  let raw: string;
  try {
    raw = readFileSync(path, "utf8");
  } catch (err) {
    throw new ConfigError(`cannot read ${path}`, { cause: err });
  }
  try {
    return JSON.parse(raw) as Config;
  } catch (err) {
    throw new ConfigError(`${path} is not valid JSON`, { cause: err });
  }
}

/** Predicate: is this string parseable JSON? */
export function isValidJSON(text: string): boolean {
  try {
    JSON.parse(text);
    return true;
  } catch {
    return false;
  }
}

export function removeCache(dir: string): void {
  try {
    rmSync(dir, { recursive: true });
  } catch {
    // Best effort: the cache directory may never have been created.
  }
}

export function apiClient(cfg: Config) {
  return createClient({ baseUrl: cfg.apiUrl, timeout: cfg.timeoutMs, retries: 3 });
}

/** "hello big world" -> "Hello Big World" */
export function titleCase(text: string): string {
  return text
    .split(/\s+/)
    .filter(Boolean)
    .map((w) => w[0]!.toUpperCase() + w.slice(1).toLowerCase())
    .join(" ");
}
