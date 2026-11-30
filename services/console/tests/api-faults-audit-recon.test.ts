import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { GET as getLedgerAudit, dynamic as ledgerDyn } from "@/app/api/audit/ledger/route";
import { POST as resetFaults, dynamic as resetDyn } from "@/app/api/faults/reset/route";
import { GET as getFaults, PUT as putFaults, dynamic as faultsDyn } from "@/app/api/faults/route";
import { GET as getFraudAlerts, dynamic as fraudDyn } from "@/app/api/fraud/alerts/route";
import {
  GET as getReconReport,
  dynamic as reconReportDyn,
} from "@/app/api/reconciliation/report/route";
import { POST as runRecon, dynamic as reconRunDyn } from "@/app/api/reconciliation/run/route";

const API_BASE = "http://payments-api.test";
const BANK_BASE = "http://bank-sim.test";
const RECON_BASE = "http://recon.test";
const server = setupServer();

beforeAll(() => server.listen({ onUnhandledFrame: "error" }));
afterEach(() => {
  server.resetHandlers();
  vi.unstubAllEnvs();
});
afterAll(() => server.close());

describe("Fault injection BFF routes", () => {
  it("proxies GET/PUT /api/faults and POST /api/faults/reset", async () => {
    vi.stubEnv("BANK_SIMULATOR_URL", BANK_BASE);
    expect(faultsDyn).toBe("force-dynamic");
    expect(resetDyn).toBe("force-dynamic");

    let capturedPut: unknown;
    server.use(
      http.get(`${BANK_BASE}/admin/faults`, () =>
        HttpResponse.json({ mode: "accept", reject_code: "AC04", seed: 42 }),
      ),
      http.put(`${BANK_BASE}/admin/faults`, async ({ request }) => {
        capturedPut = await request.json();
        return HttpResponse.json(capturedPut as Record<string, unknown>);
      }),
      http.post(`${BANK_BASE}/admin/reset`, () =>
        HttpResponse.json({ mode: "accept", reject_code: "AC04", seed: 42 }),
      ),
    );

    const trace = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
    const getRes = await getFaults(
      new Request("http://localhost/api/faults", { headers: { traceparent: trace } }),
    );
    expect(getRes.status).toBe(200);
    await expect(getRes.json()).resolves.toMatchObject({ mode: "accept" });

    const putRes = await putFaults(
      new Request("http://localhost/api/faults", {
        method: "PUT",
        headers: { traceparent: trace },
        body: JSON.stringify({
          mode: "timeout_12s",
          latency_ms: 12000,
          reject_code: "ac04",
          failure_rate: 1,
          seed: 7,
          by_bic: { cobadeffxxx: { mode: "drop", failure_rate: 0.5 } },
          extra: "stripped",
        }),
      }),
    );
    expect(putRes.status).toBe(200);
    expect(capturedPut).toEqual({
      mode: "timeout_12s",
      latency_ms: 12000,
      reject_code: "AC04",
      failure_rate: 1,
      seed: 7,
      by_bic: { COBADEFFXXX: { mode: "drop", failure_rate: 0.5 } },
    });

    const resetRes = await resetFaults(
      new Request("http://localhost/api/faults/reset", {
        method: "POST",
        headers: { traceparent: trace },
      }),
    );
    expect(resetRes.status).toBe(200);
  });

  it("validates PUT /api/faults payloads and maps bank-simulator errors", async () => {
    vi.stubEnv("BANK_SIMULATOR_URL", BANK_BASE);

    const badJson = await putFaults(
      new Request("http://localhost/api/faults", { method: "PUT", body: "{bad" }),
    );
    expect(badJson.status).toBe(400);

    for (const badBody of [
      { mode: 123 },
      { mode: "nuke" },
      { mode: "delay", latency_ms: 99_999 },
      { mode: "reject", reject_code: 123 },
      { mode: "reject", reject_code: "BAD!" },
      { mode: "drop", failure_rate: 2 },
      { mode: "accept", seed: 1.5 },
      { mode: "accept", by_bic: [] },
      { mode: "accept", by_bic: { BADBIC: { mode: "drop" } } },
      { mode: "accept", by_bic: { COBADEFFXXX: { mode: "unknown" } } },
    ]) {
      const res = await putFaults(
        new Request("http://localhost/api/faults", {
          method: "PUT",
          body: JSON.stringify(badBody),
        }),
      );
      expect(res.status).toBe(422);
    }

    server.use(
      http.get(`${BANK_BASE}/admin/faults`, () => HttpResponse.error()),
      http.put(`${BANK_BASE}/admin/faults`, () => HttpResponse.error()),
      http.post(`${BANK_BASE}/admin/reset`, () => HttpResponse.error()),
    );
    expect((await getFaults(new Request("http://localhost/api/faults"))).status).toBe(502);
    expect(
      (
        await putFaults(
          new Request("http://localhost/api/faults", { method: "PUT", body: JSON.stringify({}) }),
        )
      ).status,
    ).toBe(502);
    expect(
      (await resetFaults(new Request("http://localhost/api/faults/reset", { method: "POST" })))
        .status,
    ).toBe(502);
  });
});

describe("Audit, Fraud, and Reconciliation BFF routes", () => {
  it("proxies ledger audit, fraud alerts, and reconciliation report/run", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    vi.stubEnv("RECON_API_URL", RECON_BASE);
    expect(ledgerDyn).toBe("force-dynamic");
    expect(fraudDyn).toBe("force-dynamic");
    expect(reconReportDyn).toBe("force-dynamic");
    expect(reconRunDyn).toBe("force-dynamic");

    server.use(
      http.get(`${API_BASE}/v1/audit/ledger`, () =>
        HttpResponse.json({ invariants: { ok: true }, accounts: [] }),
      ),
      http.get(`${API_BASE}/v1/fraud/alerts`, () => HttpResponse.json({ alerts: [] })),
      http.get(`${RECON_BASE}/v1/reconciliation/report`, () =>
        HttpResponse.json({ latest_run: null, breaks: [], liquidity: { invariants_ok: true } }),
      ),
      http.post(`${RECON_BASE}/v1/reconciliation/run`, () =>
        HttpResponse.json({ latest_run: { status: "clean" }, breaks: [] }),
      ),
    );

    const trace = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
    expect(
      (
        await getLedgerAudit(
          new Request("http://localhost/api/audit/ledger?limit=15", {
            headers: { traceparent: trace },
          }),
        )
      ).status,
    ).toBe(200);
    expect(
      (
        await getFraudAlerts(
          new Request("http://localhost/api/fraud/alerts", { headers: { traceparent: trace } }),
        )
      ).status,
    ).toBe(200);
    expect(
      (
        await getReconReport(
          new Request("http://localhost/api/reconciliation/report", {
            headers: { traceparent: trace },
          }),
        )
      ).status,
    ).toBe(200);
    expect(
      (
        await runRecon(
          new Request("http://localhost/api/reconciliation/run", {
            method: "POST",
            headers: { traceparent: trace },
          }),
        )
      ).status,
    ).toBe(200);
  });

  it("validates limit query parameters and maps upstream failures cleanly", async () => {
    vi.stubEnv("PAYMENTS_API_URL", API_BASE);
    vi.stubEnv("RECON_API_URL", RECON_BASE);

    expect((await getLedgerAudit(new Request("http://localhost/api/audit/ledger?limit=abc"))).status).toBe(400);
    expect((await getLedgerAudit(new Request("http://localhost/api/audit/ledger?limit=500"))).status).toBe(400);
    expect((await getFraudAlerts(new Request("http://localhost/api/fraud/alerts?limit=0"))).status).toBe(400);

    server.use(
      http.get(`${API_BASE}/v1/audit/ledger`, () => HttpResponse.error()),
      http.get(`${API_BASE}/v1/fraud/alerts`, () => HttpResponse.error()),
      http.get(`${RECON_BASE}/v1/reconciliation/report`, () => HttpResponse.error()),
      http.post(`${RECON_BASE}/v1/reconciliation/run`, () => HttpResponse.error()),
    );

    expect((await getLedgerAudit(new Request("http://localhost/api/audit/ledger"))).status).toBe(502);
    expect((await getFraudAlerts(new Request("http://localhost/api/fraud/alerts"))).status).toBe(502);
    expect((await getReconReport(new Request("http://localhost/api/reconciliation/report"))).status).toBe(502);
    expect(
      (await runRecon(new Request("http://localhost/api/reconciliation/run", { method: "POST" })))
        .status,
    ).toBe(502);
  });
});
