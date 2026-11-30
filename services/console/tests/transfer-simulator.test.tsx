import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { TransferSimulator } from "@/components/TransferSimulator";
import type { Payment } from "@/lib/types";

const server = setupServer();

class MockEventSource {
  static instances: MockEventSource[] = [];
  readonly url: string;
  closed = false;
  onopen: ((ev: Event) => void) | null = null;
  private listeners = new Map<string, Array<(ev: Event) => void>>();

  constructor(url: string) {
    this.url = url;
    MockEventSource.instances.push(this);
  }

  addEventListener(type: string, cb: (ev: Event) => void) {
    const existing = this.listeners.get(type) ?? [];
    existing.push(cb);
    this.listeners.set(type, existing);
  }

  emitOpen() {
    this.onopen?.(new Event("open"));
  }

  emit(type: string, data: unknown) {
    const event = new MessageEvent(type, {
      data: typeof data === "string" ? data : JSON.stringify(data),
    });
    for (const cb of this.listeners.get(type) ?? []) {
      cb(event);
    }
  }

  close() {
    this.closed = true;
  }
}

const BASE_PAYMENT: Payment = {
  id: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
  end_to_end_id: "E2E-TEST-001",
  uetr: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
  debtor_account_id: "11111111-1111-4111-8111-111111111111",
  creditor_iban: "ES7921000813610123456789",
  creditor_bic: "CAIXESBBXXX",
  creditor_name: "María García López",
  amount_minor: 25_000,
  currency: "EUR",
  remittance_info: "Invoice 2026-0418",
  status: "reserved",
  hold_id: "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
  created_at: "2026-11-30T10:00:00Z",
  updated_at: "2026-11-30T10:00:00Z",
};

beforeAll(() => {
  server.listen({ onUnhandledFrame: "error" });
  vi.stubGlobal("EventSource", MockEventSource);
});

afterEach(() => {
  server.resetHandlers();
  MockEventSource.instances = [];
});

afterAll(() => {
  server.close();
  vi.unstubAllGlobals();
});

describe("TransferSimulator", () => {
  it("completes MTCH VoP, authorises transfer, and streams reserved -> settled via SSE", async () => {
    const user = userEvent.setup();
    server.use(
      http.post("*/api/vop", () =>
        HttpResponse.json({
          outcome: "MTCH",
          reason_code: "MATCH",
          requires_acknowledgement: false,
          degraded: false,
          latency_us: 280,
        }),
      ),
      http.post("*/api/payments", () => HttpResponse.json(BASE_PAYMENT, { status: 201 })),
    );

    render(<TransferSimulator />);

    const authoriseBtn = screen.getByRole("button", {
      name: /2\. Authorise & Send Instant Transfer/i,
    });
    expect(authoriseBtn).toBeDisabled();

    await user.click(screen.getByRole("button", { name: /1\. Verify Payee/i }));

    expect(await screen.findByText(/MTCH — Match/i)).toBeInTheDocument();
    expect(authoriseBtn).toBeEnabled();

    await user.click(authoriseBtn);

    expect(await screen.findByText("€250.00")).toBeInTheDocument();
    expect(MockEventSource.instances).toHaveLength(1);
    const es = MockEventSource.instances[0]!;
    expect(es.url).toBe(`/api/payments/${BASE_PAYMENT.id}/stream`);

    act(() => {
      es.emitOpen();
      es.emit("status", BASE_PAYMENT);
      es.emit("status", "{malformed");
      es.emit("status", {
        ...BASE_PAYMENT,
        status: "settled",
        updated_at: "2026-11-30T10:00:01.500Z",
      });
    });

    expect(await screen.findByText("Settled")).toBeInTheDocument();
    expect(screen.getByText(/1\.5s \/ 10\.0s/)).toBeInTheDocument();
    expect(es.closed).toBe(true);
  });

  it("cancels in-flight VoP response when beneficiary name is edited before it resolves", async () => {
    const user = userEvent.setup();
    let resolveVop!: (res: Response) => void;
    server.use(
      http.post(
        "*/api/vop",
        () =>
          new Promise<Response>((resolve) => {
            resolveVop = resolve;
          }),
      ),
    );

    render(<TransferSimulator />);
    await user.click(screen.getByRole("button", { name: /1\. Verify Payee/i }));

    // Edit beneficiary name while VoP request is still in flight
    await user.type(screen.getByLabelText("Beneficiary Name"), " Jr");

    // Late MTCH response arrives for old payee -> must be ignored!
    await act(async () => {
      resolveVop(
        HttpResponse.json({
          outcome: "MTCH",
          reason_code: "MATCH",
          requires_acknowledgement: false,
          degraded: false,
          latency_us: 200,
        }),
      );
      await Promise.resolve();
    });

    expect(screen.queryByText(/MTCH — Match/i)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /2\. Authorise/i })).toBeDisabled();
  });

  it("handles CMTC close match suggestion application and invalidates stale VoP on edit", async () => {
    const user = userEvent.setup();
    server.use(
      http.post("*/api/vop", () =>
        HttpResponse.json({
          outcome: "CMTC",
          suggested_name: "María García López",
          reason_code: "CLOSE_MATCH",
          requires_acknowledgement: true,
          degraded: false,
          latency_us: 1400,
        }),
      ),
    );

    render(<TransferSimulator />);
    await user.click(screen.getByRole("button", { name: /Close Match \(CMTC\)/i }));
    await user.click(screen.getByRole("button", { name: /1\. Verify Payee/i }));

    expect(await screen.findByText(/CMTC — Close Match/i)).toBeInTheDocument();
    expect(screen.getByText("María García López")).toBeInTheDocument();

    const authoriseBtn = screen.getByRole("button", { name: /2\. Authorise/i });
    expect(authoriseBtn).toBeDisabled();

    await user.click(screen.getByRole("checkbox"));
    expect(authoriseBtn).toBeEnabled();

    await user.click(screen.getByRole("button", { name: "Use suggested name" }));
    expect(screen.getByLabelText("Beneficiary Name")).toHaveValue("María García López");
    expect(screen.queryByText(/CMTC — Close Match/i)).not.toBeInTheDocument();
    expect(authoriseBtn).toBeDisabled();
  });

  it("enforces explicit liability acknowledgement on NMTC and handles NOAP degraded mode", async () => {
    const user = userEvent.setup();
    server.use(
      http.post("*/api/vop", async ({ request }) => {
        const body = (await request.json()) as { bic?: string };
        if (body.bic === "FAILDEFFXXX") {
          return HttpResponse.json({
            outcome: "NOAP",
            reason_code: "PSP_UNAVAILABLE",
            requires_acknowledgement: true,
            degraded: true,
            latency_us: 500_000,
          });
        }
        return HttpResponse.json({
          outcome: "NMTC",
          reason_code: "NO_MATCH",
          requires_acknowledgement: true,
          degraded: false,
          latency_us: 410,
        });
      }),
    );

    render(<TransferSimulator />);

    await user.click(screen.getByRole("button", { name: /Name Mismatch \(NMTC\)/i }));
    await user.click(screen.getByRole("button", { name: /1\. Verify Payee/i }));
    expect(await screen.findByText(/NMTC — No Match/i)).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent(/payer liability/i);
    expect(screen.getByRole("button", { name: /2\. Authorise/i })).toBeDisabled();

    await user.click(screen.getByRole("button", { name: /PSP Degraded \(NOAP\)/i }));
    await user.click(screen.getByRole("button", { name: /1\. Verify Payee/i }));
    expect(await screen.findByText(/NOAP — Verification Not Possible/i)).toBeInTheDocument();
    expect(screen.getByText(/PSP_UNAVAILABLE · degraded/i)).toBeInTheDocument();
  });

  it("preserves Idempotency-Key across identical retries, rotates on field edit, and supports Refresh status", async () => {
    const user = userEvent.setup();
    const seenKeys: string[] = [];
    server.use(
      http.post("*/api/vop", () =>
        HttpResponse.json({
          outcome: "MTCH",
          reason_code: "MATCH",
          requires_acknowledgement: false,
          degraded: false,
          latency_us: 200,
        }),
      ),
      http.post("*/api/payments", ({ request }) => {
        const key = request.headers.get("Idempotency-Key") ?? "";
        const isReplay = seenKeys.includes(key);
        seenKeys.push(key);
        return HttpResponse.json(BASE_PAYMENT, {
          status: 201,
          headers: isReplay ? { "Idempotent-Replay": "true" } : undefined,
        });
      }),
      http.get(`*/api/payments/${BASE_PAYMENT.id}`, () =>
        HttpResponse.json({
          ...BASE_PAYMENT,
          status: "reverted",
          updated_at: "2026-11-30T10:00:12.000Z",
        }),
      ),
    );

    render(<TransferSimulator />);
    await user.click(screen.getByRole("button", { name: /1\. Verify Payee/i }));
    await screen.findByText(/MTCH — Match/i);

    // First submit
    await user.click(screen.getByRole("button", { name: /2\. Authorise/i }));
    await screen.findByText("€250.00");

    // Identical retry sends the exact same Idempotency-Key -> triggers real replay
    await user.click(screen.getByRole("button", { name: /2\. Authorise/i }));
    expect(await screen.findByText(/Idempotent replay/i)).toBeInTheDocument();
    expect(seenKeys[0]).toBe(seenKeys[1]);

    // SSE stream_error shows sanitized detail, then Refresh status recovers terminal reverted + SLA breach
    const latestEs = MockEventSource.instances.at(-1)!;
    act(() => {
      latestEs.emit("stream_error", { code: "upstream_unavailable", detail: "Temporary outage" });
    });
    expect(await screen.findByText("Temporary outage")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Refresh status" }));
    expect(await screen.findByText(/Reverted \(Hold Released\)/i)).toBeInTheDocument();
    expect(screen.getByText(/12\.0s \/ 10\.0s · SLA exceeded/i)).toBeInTheDocument();

    // Editing amount rotates Idempotency-Key automatically
    const amountInput = screen.getByLabelText("Amount (EUR)");
    await user.clear(amountInput);
    await user.type(amountInput, "300.00");
    await user.click(screen.getByRole("button", { name: /2\. Authorise/i }));
    await waitFor(() => expect(seenKeys).toHaveLength(3));
    expect(seenKeys[2]).not.toBe(seenKeys[1]);
  });

  it("surfaces 403 sanctions_blocked, invalid amount, VoP/payment errors, and SSE timeout/error/complete", async () => {
    const user = userEvent.setup();
    let capturedPaymentBody: Record<string, unknown> | null = null;
    server.use(
      http.post("*/api/vop", () =>
        HttpResponse.json(
          { code: "invalid_iban", detail: "mod-97 checksum failed" },
          { status: 422 },
        ),
      ),
    );

    render(<TransferSimulator />);
    await user.click(screen.getByRole("button", { name: /1\. Verify Payee/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/invalid_iban/i);

    server.use(http.post("*/api/vop", () => HttpResponse.error()));
    await user.click(screen.getByRole("button", { name: /1\. Verify Payee/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/Could not reach Verification/i);

    // Edit all fields and verify exact payload reaches /api/payments
    await user.clear(screen.getByLabelText("Debtor Account UUID"));
    await user.type(
      screen.getByLabelText("Debtor Account UUID"),
      "99999999-9999-4999-8999-999999999999",
    );
    await user.clear(screen.getByLabelText("Creditor IBAN"));
    await user.type(screen.getByLabelText("Creditor IBAN"), "ES9121000418450200051332");
    await user.clear(screen.getByLabelText("Creditor BIC"));
    await user.type(screen.getByLabelText("Creditor BIC"), "CAIXESBBXXX");
    await user.clear(screen.getByLabelText("Beneficiary Name"));
    await user.type(screen.getByLabelText("Beneficiary Name"), "Inditex");
    await user.selectOptions(screen.getByLabelText("Party Type"), "legal_entity");
    await user.clear(screen.getByLabelText("EndToEndId"));
    await user.type(screen.getByLabelText("EndToEndId"), "E2E-CUSTOM-99");
    await user.clear(screen.getByLabelText("Remittance Information (optional)"));
    await user.type(screen.getByLabelText("Remittance Information (optional)"), "Custom ref");

    server.use(
      http.post("*/api/vop", () =>
        HttpResponse.json({
          outcome: "MTCH",
          reason_code: "MATCH",
          requires_acknowledgement: false,
          degraded: false,
          latency_us: 150,
        }),
      ),
      http.post("*/api/payments", () =>
        HttpResponse.json(
          {
            code: "sanctions_blocked",
            detail: "payment blocked by EU sanctions pre-screening",
          },
          { status: 403 },
        ),
      ),
    );

    await user.click(screen.getByRole("button", { name: /1\. Verify Payee/i }));
    await screen.findByText(/MTCH — Match/i);

    // Amount > €100,000.00 rejected client-side with aria-invalid
    const amountInput = screen.getByLabelText("Amount (EUR)");
    await user.clear(amountInput);
    await user.type(amountInput, "100000.01");
    await user.click(screen.getByRole("button", { name: /2\. Authorise/i }));
    expect(amountInput).toHaveAttribute("aria-invalid", "true");
    expect(await screen.findByRole("alert")).toHaveTextContent(/€100,000\.00/);

    // Valid amount -> 403 sanctions_blocked
    await user.clear(amountInput);
    await user.type(amountInput, "4500.00");
    await user.click(screen.getByRole("button", { name: /2\. Authorise/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/403 sanctions_blocked/i);

    // Network error on submit
    server.use(http.post("*/api/payments", () => HttpResponse.error()));
    await user.click(screen.getByRole("button", { name: /2\. Authorise/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/Could not reach payments API/i);

    // Succeed submit -> assert exact forwarded JSON payload + SSE timeout & native error & refresh error
    server.use(
      http.post("*/api/payments", async ({ request }) => {
        capturedPaymentBody = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json(BASE_PAYMENT, { status: 201 });
      }),
      http.get(`*/api/payments/${BASE_PAYMENT.id}`, () => HttpResponse.error()),
    );

    await user.click(screen.getByRole("button", { name: /New E2E \/ Idempotency Key/i }));
    await user.click(screen.getByRole("button", { name: /2\. Authorise/i }));
    await screen.findByText("€250.00");

    expect(capturedPaymentBody).toMatchObject({
      debtor_account_id: "99999999-9999-4999-8999-999999999999",
      creditor_iban: "ES9121000418450200051332",
      creditor_bic: "CAIXESBBXXX",
      creditor_name: "Inditex",
      amount_minor: 450_000,
      currency: "EUR",
      remittance_info: "Custom ref",
    });

    const es1 = MockEventSource.instances.at(-1)!;
    act(() => {
      es1.emit("timeout", { detail: "Window elapsed" });
    });
    expect(await screen.findByText("Window elapsed")).toBeInTheDocument();
    expect(es1.closed).toBe(true);

    // Refresh network error
    await user.click(screen.getByRole("button", { name: "Refresh status" }));
    expect(await screen.findByText(/Could not reach payments API to refresh/i)).toBeInTheDocument();

    // Refresh HTTP 500 error
    server.use(
      http.get(`*/api/payments/${BASE_PAYMENT.id}`, () =>
        HttpResponse.json({ code: "internal" }, { status: 500 }),
      ),
    );
    await user.click(screen.getByRole("button", { name: "Refresh status" }));
    expect(await screen.findByText(/Failed to refresh payment status \(HTTP 500\)/i)).toBeInTheDocument();

    // Test SSE native error + complete events
    await user.click(screen.getByRole("button", { name: /2\. Authorise/i }));
    const es2 = MockEventSource.instances.at(-1)!;
    act(() => {
      es2.emit("error", {});
    });
    expect(await screen.findByText(/Live SSE stream interrupted/i)).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: /2\. Authorise/i }));
    const es3 = MockEventSource.instances.at(-1)!;
    act(() => {
      es3.emit("complete", { id: BASE_PAYMENT.id, status: "settled" });
    });
    expect(es3.closed).toBe(true);
  });
});
