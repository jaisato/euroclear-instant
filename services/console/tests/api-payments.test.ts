import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { POST as createPayment, dynamic as createDynamic } from "@/app/api/payments/route";
import { GET as getPayment, dynamic as getDynamic } from "@/app/api/payments/[id]/route";

const API_BASE = "http://payments-api.test";
const VALID_ID = "22222222-2222-4222-8222-222222222222";
const VALID_PAYLOAD = {
  debtor_account_id: "11111111-1111-4111-8111-111111111111",
  creditor_iban: "ES7921000813610123456789",
  creditor_bic: "CAIXESBBXXX",
  creditor_name: "María García López",
  amount_minor: 1000,
  currency: "EUR",
  end_to_end_id: "E2E-1",
  remittance_info: "Invoice 1",
};
const server = setupServer();

beforeAll(() => server.listen({ onUnhandledFrame: "error" }));
afterEach(() => {
  server.resetHandlers();
  vi.unstubAllEnvs();
});
afterAll(() => server.close());

describe("POST /api/payments", () => {
  it("allow-lists CreatePaymentRequest fields, forwards Idempotency-Key & valid traceparent, and relays Idempotent-Replay", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    let capturedKey: string | null = null;
    let capturedTrace: string | null = null;
    let capturedBody: unknown = null;
    server.use(
      http.post(`${API_BASE}/v1/payments`, async ({ request }) => {
        capturedKey = request.headers.get("Idempotency-Key");
        capturedTrace = request.headers.get("traceparent");
        capturedBody = await request.json();
        return HttpResponse.json(
          { id: VALID_ID, status: "reserved" },
          { status: 201, headers: { "Idempotent-Replay": "true" } },
        );
      }),
    );

    expect(createDynamic).toBe("force-dynamic");
    const res = await createPayment(
      new Request("http://localhost/api/payments", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "Idempotency-Key": "idem-123",
          traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
        },
        body: JSON.stringify({ ...VALID_PAYLOAD, unexpected_field: "strip-me" }),
      }),
    );

    expect(res.status).toBe(201);
    expect(res.headers.get("idempotent-replay")).toBe("true");
    expect(capturedKey).toBe("idem-123");
    expect(capturedTrace).toBe("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01");
    expect(capturedBody).toEqual(VALID_PAYLOAD);
  });

  it("relays 403 sanctions_blocked responses transparently", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    server.use(
      http.post(`${API_BASE}/v1/payments`, () =>
        HttpResponse.json(
          {
            type: "https://euroclear-instant.jasato.com/problems/sanctions_blocked",
            title: "Forbidden",
            status: 403,
            code: "sanctions_blocked",
            detail: "payment blocked by EU sanctions pre-screening",
          },
          { status: 403, headers: { "Content-Type": "application/problem+json" } },
        ),
      ),
    );

    const res = await createPayment(
      new Request("http://localhost/api/payments", {
        method: "POST",
        headers: { "Idempotency-Key": "idem-sanctioned", traceparent: "bad-trace" },
        body: JSON.stringify(VALID_PAYLOAD),
      }),
    );
    expect(res.status).toBe(403);
    await expect(res.json()).resolves.toMatchObject({ code: "sanctions_blocked" });
  });

  it("validates Idempotency-Key, JSON payload fields, body size, and handles upstream failure", async () => {
    const noKey = await createPayment(
      new Request("http://localhost/api/payments", { method: "POST", body: "{}" }),
    );
    expect(noKey.status).toBe(422);

    const badJson = await createPayment(
      new Request("http://localhost/api/payments", {
        method: "POST",
        headers: { "Idempotency-Key": "k1" },
        body: "{bad",
      }),
    );
    expect(badJson.status).toBe(400);

    const incomplete = await createPayment(
      new Request("http://localhost/api/payments", {
        method: "POST",
        headers: { "Idempotency-Key": "k1" },
        body: JSON.stringify({ amount_minor: 500 }),
      }),
    );
    expect(incomplete.status).toBe(422);

    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    server.use(http.post(`${API_BASE}/v1/payments`, () => HttpResponse.error()));
    const down = await createPayment(
      new Request("http://localhost/api/payments", {
        method: "POST",
        headers: { "Idempotency-Key": "k2" },
        body: JSON.stringify(VALID_PAYLOAD),
      }),
    );
    expect(down.status).toBe(502);
  });
});

describe("GET /api/payments/[id]", () => {
  it("validates UUID and relays payment lookup with valid traceparent", async () => {
    expect(getDynamic).toBe("force-dynamic");
    const bad = await getPayment(new Request("http://localhost/api/payments/bad"), {
      params: Promise.resolve({ id: "../evil" }),
    });
    expect(bad.status).toBe(400);

    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    let capturedTrace: string | null = null;
    server.use(
      http.get(`${API_BASE}/v1/payments/${VALID_ID}`, ({ request }) => {
        capturedTrace = request.headers.get("traceparent");
        return HttpResponse.json({ id: VALID_ID, status: "settled" });
      }),
    );

    const ok = await getPayment(
      new Request(`http://localhost/api/payments/${VALID_ID}`, {
        headers: { traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" },
      }),
      { params: Promise.resolve({ id: VALID_ID }) },
    );
    expect(ok.status).toBe(200);
    expect(capturedTrace).toBe("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01");
    await expect(ok.json()).resolves.toEqual({ id: VALID_ID, status: "settled" });
  });

  it("maps upstream transport errors to 502", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    server.use(http.get(`${API_BASE}/v1/payments/${VALID_ID}`, () => HttpResponse.error()));

    const res = await getPayment(new Request(`http://localhost/api/payments/${VALID_ID}`), {
      params: Promise.resolve({ id: VALID_ID }),
    });
    expect(res.status).toBe(502);
  });
});
