import { act, renderHook } from "@testing-library/react";
import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import type { Payment } from "@/lib/types";
import { usePaymentStream } from "@/lib/use-payment-stream";

const server = setupServer();

class StubEventSource {
  static instances: StubEventSource[] = [];
  closed = false;
  onopen: ((ev: Event) => void) | null = null;
  private listeners = new Map<string, Array<(ev: Event) => void>>();

  constructor(public readonly url: string) {
    StubEventSource.instances.push(this);
  }

  addEventListener(type: string, cb: (ev: Event) => void) {
    const list = this.listeners.get(type) ?? [];
    list.push(cb);
    this.listeners.set(type, list);
  }

  emitOpen() {
    this.onopen?.(new Event("open"));
  }

  emit(type: string, raw: string) {
    const event = new MessageEvent(type, { data: raw });
    for (const cb of this.listeners.get(type) ?? []) {
      cb(event);
    }
  }

  close() {
    this.closed = true;
  }
}

const PAYMENT_A: Payment = {
  id: "11111111-1111-4111-8111-111111111111",
  end_to_end_id: "E2E-A",
  uetr: "22222222-2222-4222-8222-222222222222",
  debtor_account_id: "33333333-3333-4333-8333-333333333333",
  creditor_iban: "ES7921000813610123456789",
  creditor_bic: "CAIXESBBXXX",
  creditor_name: "María García López",
  amount_minor: 5000,
  currency: "EUR",
  status: "reserved",
  hold_id: "44444444-4444-4444-8444-444444444444",
  created_at: "2026-11-30T10:00:00Z",
  updated_at: "2026-11-30T10:00:00Z",
};

beforeAll(() => {
  server.listen({ onUnhandledFrame: "error" });
  vi.stubGlobal("EventSource", StubEventSource);
});

afterEach(() => {
  server.resetHandlers();
  StubEventSource.instances = [];
  vi.useRealTimers();
});

afterAll(() => {
  server.close();
  vi.unstubAllGlobals();
});

describe("usePaymentStream", () => {
  it("ignores callbacks from replaced EventSource instances and ticks elapsed timer", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-11-30T10:00:01.000Z"));

    const { result } = renderHook(() => usePaymentStream());

    // Calling refreshPayment while idle is a safe no-op
    act(() => {
      void result.current.refreshPayment();
    });

    act(() => {
      result.current.trackPayment(PAYMENT_A, false);
    });
    const firstEs = StubEventSource.instances[0]!;

    // Advance interval timer
    act(() => {
      vi.advanceTimersByTime(200);
    });
    expect(result.current.elapsedMs).toBeGreaterThanOrEqual(1150);

    // Replace with a second stream
    act(() => {
      result.current.trackPayment({ ...PAYMENT_A, id: "55555555-5555-4555-8555-555555555555" }, false);
    });
    expect(firstEs.closed).toBe(true);

    // Late events on firstEs must be completely ignored
    act(() => {
      firstEs.emitOpen();
      firstEs.emit("status", JSON.stringify({ ...PAYMENT_A, status: "settled" }));
      firstEs.emit("complete", "{}");
      firstEs.emit("timeout", "{}");
      firstEs.emit("stream_error", "{}");
      firstEs.emit("error", "");
    });
    expect(result.current.payment?.id).toBe("55555555-5555-4555-8555-555555555555");
    expect(result.current.streamState).toBe("connecting");
  });

  it("handles malformed JSON in timeout/stream_error and already-terminal payments", async () => {
    server.use(
      http.get(`*/api/payments/${PAYMENT_A.id}`, () =>
        HttpResponse.json({
          ...PAYMENT_A,
          status: "uncertain",
          updated_at: "2026-11-30T10:00:06Z",
        }),
      ),
    );
    const { result } = renderHook(() => usePaymentStream());

    // Malformed timeout JSON falls back to default message
    act(() => {
      result.current.trackPayment(PAYMENT_A, false);
    });
    act(() => {
      StubEventSource.instances.at(-1)!.emit("timeout", "{not-json");
    });
    expect(result.current.streamError).toContain("Live stream window elapsed");

    // Malformed stream_error JSON falls back to default message
    act(() => {
      result.current.trackPayment(PAYMENT_A, false);
    });
    act(() => {
      StubEventSource.instances.at(-1)!.emit("stream_error", "{not-json");
    });
    expect(result.current.streamError).toContain("upstream error");

    // Non-terminal refresh updates payment without closing stream
    await act(async () => {
      await result.current.refreshPayment();
    });
    expect(result.current.payment?.status).toBe("uncertain");

    // Terminal payment closes immediately with elapsed derived from invalid/valid timestamps
    act(() => {
      result.current.trackPayment(
        {
          ...PAYMENT_A,
          status: "settled",
          created_at: "not-a-date",
          updated_at: "not-a-date",
        },
        false,
      );
    });
    expect(result.current.streamState).toBe("closed");
  });
});
