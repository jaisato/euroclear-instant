/** Maximum single SEPA Instant transfer amount in minor units (€100,000.00), matching payments-api DefaultRules. */
export const MAX_SEPA_INST_MINOR = 10_000_000;

const AMOUNT_RE = /^(\d{1,9})(?:[.,](\d{1,2}))?$/;

/**
 * Formats an integer EUR minor-unit amount (cents) without floating-point drift.
 * Example: 12550 -> "€125.50", -50 -> "-€0.50".
 */
export function formatEurMinor(minor: number): string {
  if (!Number.isSafeInteger(minor)) {
    return "€0.00";
  }
  const negative = minor < 0;
  const abs = Math.abs(minor);
  const whole = Math.floor(abs / 100);
  const cents = abs % 100;
  const grouped = whole.toString().replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  const formatted = `€${grouped}.${cents.toString().padStart(2, "0")}`;
  return negative ? `-${formatted}` : formatted;
}

/**
 * Parses a decimal EUR string (e.g. "125.50" or "125,5") into strictly positive
 * integer minor units. Returns null on invalid syntax, <= 0, or above MAX_SEPA_INST_MINOR.
 */
export function parseEurToMinor(raw: string): number | null {
  const trimmed = raw.trim();
  const match = AMOUNT_RE.exec(trimmed);
  if (!match) {
    return null;
  }
  const wholePart = match[1];
  if (!wholePart) {
    return null;
  }
  const whole = Number.parseInt(wholePart, 10);
  const fracRaw = match[2] ?? "";
  const cents =
    fracRaw.length === 0
      ? 0
      : fracRaw.length === 1
        ? Number.parseInt(fracRaw, 10) * 10
        : Number.parseInt(fracRaw, 10);
  const minor = whole * 100 + cents;
  if (minor <= 0 || minor > MAX_SEPA_INST_MINOR) {
    return null;
  }
  return minor;
}

/** Groups an IBAN in 4-character blocks for visual verification. */
export function formatIban(iban: string): string {
  const compact = iban.replace(/\s+/g, "").toUpperCase();
  return compact.replace(/(.{4})(?=.)/g, "$1 ");
}

/** Formats microsecond latency into a compact human-readable string. */
export function formatLatencyUs(latencyUs: number): string {
  if (latencyUs < 1000) {
    return `${latencyUs} µs`;
  }
  return `${(latencyUs / 1000).toFixed(1)} ms`;
}

/** Generates an ISO 20022 compliant EndToEndId (<= 35 ASCII chars). */
export function generateEndToEndId(now: Date = new Date()): string {
  const stamp = now
    .toISOString()
    .replace(/[-:T.Z]/g, "")
    .slice(0, 14);
  const suffix = randomHex(6);
  return `E2E-${stamp}-${suffix}`;
}

/** Generates a fresh Idempotency-Key UUID-like identifier. */
export function generateIdempotencyKey(): string {
  if (typeof globalThis.crypto?.randomUUID === "function") {
    return globalThis.crypto.randomUUID();
  }
  return `idem-${Date.now().toString(36)}-${randomHex(12)}`;
}

function randomHex(length: number): string {
  const bytes = new Uint8Array(Math.ceil(length / 2));
  globalThis.crypto.getRandomValues(bytes);
  return Array.from(bytes, (b) => b.toString(16).padStart(2, "0"))
    .join("")
    .slice(0, length)
    .toUpperCase();
}
