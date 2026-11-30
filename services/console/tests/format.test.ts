import {
  formatEurMinor,
  formatIban,
  formatLatencyUs,
  generateEndToEndId,
  generateIdempotencyKey,
  MAX_SEPA_INST_MINOR,
  parseEurToMinor,
} from "@/lib/format";

describe("formatEurMinor", () => {
  it("formats positive, zero, large, and negative minor units without float drift", () => {
    expect(formatEurMinor(0)).toBe("€0.00");
    expect(formatEurMinor(5)).toBe("€0.05");
    expect(formatEurMinor(12550)).toBe("€125.50");
    expect(formatEurMinor(10_000_000)).toBe("€100,000.00");
    expect(formatEurMinor(-50)).toBe("-€0.50");
    expect(formatEurMinor(Number.NaN)).toBe("€0.00");
  });
});

describe("parseEurToMinor", () => {
  it("parses valid dot and comma EUR strings to integer minor units up to €100,000.00", () => {
    expect(parseEurToMinor("250")).toBe(25_000);
    expect(parseEurToMinor("125.5")).toBe(12_550);
    expect(parseEurToMinor("125,50")).toBe(12_550);
    expect(parseEurToMinor(" 0.01 ")).toBe(1);
    expect(parseEurToMinor("100000.00")).toBe(MAX_SEPA_INST_MINOR);
  });

  it("rejects zero, negative, malformed, >2 decimals, and amounts above €100,000.00 SCT Inst ceiling", () => {
    expect(parseEurToMinor("")).toBeNull();
    expect(parseEurToMinor("0")).toBeNull();
    expect(parseEurToMinor("0.00")).toBeNull();
    expect(parseEurToMinor("-10.00")).toBeNull();
    expect(parseEurToMinor("10.123")).toBeNull();
    expect(parseEurToMinor("1e5")).toBeNull();
    expect(parseEurToMinor("100000.01")).toBeNull();
  });
});

describe("formatIban and formatLatencyUs", () => {
  it("groups IBAN characters in blocks of 4", () => {
    expect(formatIban("es79 21000813610123456789")).toBe("ES79 2100 0813 6101 2345 6789");
  });

  it("formats sub-millisecond and millisecond latencies", () => {
    expect(formatLatencyUs(420)).toBe("420 µs");
    expect(formatLatencyUs(1500)).toBe("1.5 ms");
  });
});

describe("identifier generators", () => {
  it("produces ISO 20022 compliant EndToEndId and Idempotency-Key values", () => {
    const e2e = generateEndToEndId(new Date("2026-11-30T12:34:56.000Z"));
    expect(e2e).toMatch(/^E2E-20261130123456-[0-9A-F]{6}$/);
    expect(e2e.length).toBeLessThanOrEqual(35);

    const key = generateIdempotencyKey();
    expect(key.length).toBeGreaterThanOrEqual(16);
  });

  it("falls back cleanly when crypto.randomUUID is unavailable", () => {
    const original = globalThis.crypto.randomUUID;
    Object.defineProperty(globalThis.crypto, "randomUUID", {
      value: undefined,
      configurable: true,
    });
    try {
      const key = generateIdempotencyKey();
      expect(key).toMatch(/^idem-[a-z0-9]+-[0-9A-F]{12}$/);
    } finally {
      Object.defineProperty(globalThis.crypto, "randomUUID", {
        value: original,
        configurable: true,
      });
    }
  });
});
