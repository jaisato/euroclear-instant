import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { POST, dynamic } from "@/app/api/vop/route";

const API_BASE = "http://payments-api.test";
const server = setupServer();

beforeAll(() => server.listen({ onUnhandledFrame: "error" }));
afterEach(() => {
  server.resetHandlers();
  vi.unstubAllEnvs();
});
afterAll(() => server.close());

describe("POST /api/vop", () => {
  it("proxies valid VoP verification requests and valid traceparent to payments-api", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    let receivedBody: unknown;
    let receivedTrace: string | null = null;
    server.use(
      http.post(`${API_BASE}/v1/vop`, async ({ request }) => {
        receivedBody = await request.json();
        receivedTrace = request.headers.get("traceparent");
        return HttpResponse.json({
          outcome: "MTCH",
          reason_code: "MATCH",
          requires_acknowledgement: false,
          degraded: false,
          latency_us: 320,
        });
      }),
    );

    expect(dynamic).toBe("force-dynamic");
    const req = new Request("http://localhost/api/vop", {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
      },
      body: JSON.stringify({
        iban: "ES7921000813610123456789",
        party_name: "María García López",
        bic: "CAIXESBBXXX",
        extra_ignored: "evil",
      }),
    });

    const res = await POST(req);
    expect(res.status).toBe(200);
    expect(receivedBody).toEqual({
      iban: "ES7921000813610123456789",
      party_name: "María García López",
      party_type: "natural_person",
      bic: "CAIXESBBXXX",
    });
    expect(receivedTrace).toBe("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01");
    await expect(res.json()).resolves.toMatchObject({ outcome: "MTCH" });
  });

  it("rejects malformed JSON, non-object bodies, oversized bodies, missing fields, and bad party_type", async () => {
    const badJson = await POST(new Request("http://localhost/api/vop", { method: "POST", body: "{" }));
    expect(badJson.status).toBe(400);

    const arrBody = await POST(
      new Request("http://localhost/api/vop", { method: "POST", body: "[]" }),
    );
    expect(arrBody.status).toBe(400);

    const oversized = await POST(
      new Request("http://localhost/api/vop", {
        method: "POST",
        body: JSON.stringify({ iban: "ES79", party_name: "x".repeat(70 * 1024) }),
      }),
    );
    expect(oversized.status).toBe(413);

    const missing = await POST(
      new Request("http://localhost/api/vop", {
        method: "POST",
        body: JSON.stringify({ iban: "ES7921000813610123456789" }),
      }),
    );
    expect(missing.status).toBe(422);

    const badType = await POST(
      new Request("http://localhost/api/vop", {
        method: "POST",
        body: JSON.stringify({
          iban: "ES7921000813610123456789",
          party_name: "Test",
          party_type: "robot",
        }),
      }),
    );
    expect(badType.status).toBe(422);
  });

  it("returns sanitized 502 problem when payments-api is unreachable", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    server.use(http.post(`${API_BASE}/v1/vop`, () => HttpResponse.error()));

    const res = await POST(
      new Request("http://localhost/api/vop", {
        method: "POST",
        body: JSON.stringify({
          iban: "ES7921000813610123456789",
          party_name: "Maria Garcia",
          party_type: "natural_person",
        }),
      }),
    );
    expect(res.status).toBe(502);
    const body = await res.json();
    expect(body.code).toBe("upstream_unavailable");
    expect(JSON.stringify(body)).not.toContain("payments-api.test");
  });
});
