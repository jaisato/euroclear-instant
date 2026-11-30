import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { GET, dynamic } from "@/app/api/payments/[id]/stream/route";
import { createPaymentStreamResponse } from "@/lib/payment-stream";

const API_BASE = "http://payments-api.test";
const VALID_ID = "33333333-3333-4333-8333-333333333333";
const server = setupServer();

beforeAll(() => server.listen({ onUnhandledFrame: "error" }));
afterEach(() => {
  server.resetHandlers();
  vi.unstubAllEnvs();
});
afterAll(() => server.close());

async function readStreamText(res: Response): Promise<string> {
  const reader = res.body!.getReader();
  const decoder = new TextDecoder();
  let output = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    output += decoder.decode(value, { stream: true });
  }
  return output;
}

describe("GET /api/payments/[id]/stream", () => {
  it("rejects non-UUID payment IDs with 400", async () => {
    expect(dynamic).toBe("force-dynamic");
    const res = await GET(new Request("http://localhost/api/payments/bad/stream"), {
      params: Promise.resolve({ id: "not-a-uuid" }),
    });
    expect(res.status).toBe(400);
  });

  it("streams status transitions via SSE without HTTP/2 hop-by-hop headers and closes on terminal state", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    let calls = 0;
    server.use(
      http.get(`${API_BASE}/v1/payments/${VALID_ID}`, () => {
        calls += 1;
        if (calls <= 2) {
          return HttpResponse.json({
            id: VALID_ID,
            status: "reserved",
            updated_at: "2026-11-30T10:00:00Z",
          });
        }
        return HttpResponse.json({
          id: VALID_ID,
          status: "settled",
          updated_at: "2026-11-30T10:00:02Z",
        });
      }),
    );

    const ac = new AbortController();
    const res = createPaymentStreamResponse(VALID_ID, ac.signal, {
      pollIntervalMs: 1,
      maxPolls: 5,
    });

    expect(res.status).toBe(200);
    expect(res.headers.get("content-type")).toContain("text/event-stream");
    expect(res.headers.get("cache-control")).toBe("no-cache, no-transform");
    expect(res.headers.get("connection")).toBeNull();

    const text = await readStreamText(res);
    expect(calls).toBe(3);
    expect(text.match(/event: status/g)).toHaveLength(2);
    expect(text).toContain('"status":"reserved"');
    expect(text).toContain('"status":"settled"');
    expect(text).toContain("event: complete");
  });

  it("emits explicit timeout event when maxPolls elapses on non-terminal payment", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    server.use(
      http.get(`${API_BASE}/v1/payments/${VALID_ID}`, () =>
        HttpResponse.json({
          id: VALID_ID,
          status: "reserved",
          updated_at: "2026-11-30T10:00:00Z",
        }),
      ),
    );

    const text = await readStreamText(
      createPaymentStreamResponse(VALID_ID, new AbortController().signal, {
        pollIntervalMs: 1,
        maxPolls: 2,
      }),
    );
    expect(text).toContain("event: status");
    expect(text).toContain("event: timeout");
  });

  it("serves route handler GET for terminal payments immediately", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    server.use(
      http.get(`${API_BASE}/v1/payments/${VALID_ID}`, () =>
        HttpResponse.json({
          id: VALID_ID,
          status: "reverted",
          updated_at: "2026-11-30T10:00:11Z",
        }),
      ),
    );

    const res = await GET(new Request(`http://localhost/api/payments/${VALID_ID}/stream`), {
      params: Promise.resolve({ id: VALID_ID }),
    });
    const text = await readStreamText(res);
    expect(text).toContain('"status":"reverted"');
    expect(text).toContain("event: complete");
  });

  it("emits stream_error on upstream 404, 500, malformed JSON, or network failure", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    server.use(
      http.get(`${API_BASE}/v1/payments/${VALID_ID}`, () =>
        HttpResponse.json({ code: "not_found" }, { status: 404 }),
      ),
    );
    const notFoundText = await readStreamText(
      createPaymentStreamResponse(VALID_ID, new AbortController().signal, { maxPolls: 2 }),
    );
    expect(notFoundText).toContain("event: stream_error");
    expect(notFoundText).toContain('"code":"not_found"');

    server.use(
      http.get(`${API_BASE}/v1/payments/${VALID_ID}`, () =>
        HttpResponse.json({ code: "internal" }, { status: 500 }),
      ),
    );
    const err500Text = await readStreamText(
      createPaymentStreamResponse(VALID_ID, new AbortController().signal, { maxPolls: 2 }),
    );
    expect(err500Text).toContain("event: stream_error");
    expect(err500Text).toContain('"code":"upstream_error"');

    server.use(
      http.get(`${API_BASE}/v1/payments/${VALID_ID}`, () => new HttpResponse("not-json", { status: 200 })),
    );
    const malformedText = await readStreamText(
      createPaymentStreamResponse(VALID_ID, new AbortController().signal, { maxPolls: 2 }),
    );
    expect(malformedText).toContain("event: stream_error");
    expect(malformedText).toContain('"code":"upstream_invalid_response"');

    server.use(http.get(`${API_BASE}/v1/payments/${VALID_ID}`, () => HttpResponse.error()));
    const netText = await readStreamText(
      createPaymentStreamResponse(VALID_ID, new AbortController().signal, { maxPolls: 2 }),
    );
    expect(netText).toContain("event: stream_error");
    expect(netText).toContain('"code":"upstream_unavailable"');
  });

  it("stops immediately when AbortSignal is already aborted or client cancels", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    let calls = 0;
    server.use(
      http.get(`${API_BASE}/v1/payments/${VALID_ID}`, () => {
        calls += 1;
        return HttpResponse.json({
          id: VALID_ID,
          status: "reserved",
          updated_at: "2026-11-30T10:00:00Z",
        });
      }),
    );

    // Pre-aborted signal must not poll upstream at all
    const preAborted = new AbortController();
    preAborted.abort();
    const emptyText = await readStreamText(createPaymentStreamResponse(VALID_ID, preAborted.signal));
    expect(emptyText).toBe("");
    expect(calls).toBe(0);

    // Mid-stream abort cancels cleanly
    const ac = new AbortController();
    const res = createPaymentStreamResponse(VALID_ID, ac.signal, {
      pollIntervalMs: 5_000,
      maxPolls: 5,
    });
    const reader = res.body!.getReader();
    const first = await reader.read();
    expect(first.done).toBe(false);
    ac.abort();
    await reader.cancel();
  });
});
