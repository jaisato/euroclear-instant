import { GET, dynamic } from "@/app/api/livez/route";

describe("GET /api/livez", () => {
  it("reports ok without caching", async () => {
    vi.stubEnv("APP_VERSION", "9.9.9");
    try {
      const res = GET();
      expect(dynamic).toBe("force-dynamic");
      expect(res.status).toBe(200);
      expect(res.headers.get("cache-control")).toBe("no-store");
      await expect(res.json()).resolves.toEqual({
        status: "ok",
        service: "console",
        version: "9.9.9",
      });
    } finally {
      vi.unstubAllEnvs();
    }
  });
});
