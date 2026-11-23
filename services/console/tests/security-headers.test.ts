import { contentSecurityPolicy, securityHeaders } from "@/lib/security-headers";

describe("securityHeaders", () => {
  const byKey = (isDev: boolean) =>
    Object.fromEntries(securityHeaders(isDev).map(({ key, value }) => [key, value]));

  it("sets anti-clickjacking, sniffing, referrer and HSTS headers", () => {
    const headers = byKey(false);
    expect(headers["X-Frame-Options"]).toBe("DENY");
    expect(headers["X-Content-Type-Options"]).toBe("nosniff");
    expect(headers["Referrer-Policy"]).toBe("strict-origin-when-cross-origin");
    expect(headers["Strict-Transport-Security"]).toContain("max-age=");
    expect(headers["Permissions-Policy"]).toContain("camera=()");
  });

  it("uses a strict production CSP without eval or websockets", () => {
    const csp = contentSecurityPolicy(false);
    expect(csp).toContain("frame-ancestors 'none'");
    expect(csp).toContain("object-src 'none'");
    expect(csp).not.toContain("unsafe-eval");
    expect(csp).toContain("connect-src 'self';");
  });

  it("relaxes the CSP for React Refresh in development", () => {
    const csp = contentSecurityPolicy(true);
    expect(csp).toContain("'unsafe-eval'");
    expect(csp).toContain("connect-src 'self' ws:");
  });

  it("derives development mode from NODE_ENV by default", () => {
    vi.stubEnv("NODE_ENV", "development");
    try {
      expect(byKey(true)).toEqual(
        Object.fromEntries(securityHeaders().map(({ key, value }) => [key, value])),
      );
    } finally {
      vi.unstubAllEnvs();
    }
  });
});
