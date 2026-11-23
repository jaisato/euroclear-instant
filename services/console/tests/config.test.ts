import { getServiceInfo, SERVICE_NAME } from "@/lib/config";

describe("getServiceInfo", () => {
  it("applies defaults when variables are missing or blank", () => {
    expect(getServiceInfo({ APP_ENV: "   " })).toEqual({
      service: SERVICE_NAME,
      version: "dev",
      environment: "local",
      apiBaseUrl: "http://localhost:8080",
    });
  });

  it("reads overrides and strips trailing slashes from the API URL", () => {
    expect(
      getServiceInfo({
        APP_VERSION: "1.4.0",
        APP_ENV: "production",
        PAYMENTS_API_URL: "https://euroclear-instant.jasato.com/api//",
      }),
    ).toEqual({
      service: SERVICE_NAME,
      version: "1.4.0",
      environment: "production",
      apiBaseUrl: "https://euroclear-instant.jasato.com/api",
    });
  });

  it("falls back to process.env by default", () => {
    vi.stubEnv("APP_ENV", "ci");
    try {
      expect(getServiceInfo().environment).toBe("ci");
    } finally {
      vi.unstubAllEnvs();
    }
  });
});
