import { fetchPaymentsApi, MAX_UPSTREAM_BODY_BYTES, readBoundedText } from "@/lib/upstream";
import { isTerminalPaymentStatus, type Payment } from "@/lib/types";

const DEFAULT_POLL_MS = 400;
const DEFAULT_MAX_POLLS = 50; // 20s ceiling (> 10s SEPA Instant SLA + grace)

export type StreamOptions = {
  pollIntervalMs?: number;
  maxPolls?: number;
  sleep?: (ms: number, signal: AbortSignal) => Promise<void>;
};

function defaultSleep(ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) {
    return Promise.resolve();
  }
  return new Promise((resolve) => {
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      resolve();
    };
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

function encodeSse(event: string, data: unknown): Uint8Array {
  return new TextEncoder().encode(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
}

function safeEnqueue(
  controller: ReadableStreamDefaultController<Uint8Array>,
  signal: AbortSignal,
  chunk: Uint8Array,
): boolean {
  if (signal.aborted) {
    return false;
  }
  try {
    controller.enqueue(chunk);
    return true;
  } catch {
    return false;
  }
}

/**
 * Creates a bounded Server-Sent Events stream for payment lifecycle updates.
 * Accepts optional poll interval / sleep overrides for deterministic testing.
 */
export function createPaymentStreamResponse(
  id: string,
  signal: AbortSignal,
  opts: StreamOptions = {},
): Response {
  const pollIntervalMs = opts.pollIntervalMs ?? DEFAULT_POLL_MS;
  const maxPolls = opts.maxPolls ?? DEFAULT_MAX_POLLS;
  const sleep = opts.sleep ?? defaultSleep;

  const streamAbort = new AbortController();
  const onRequestAbort = () => streamAbort.abort();
  if (signal.aborted) {
    streamAbort.abort();
  } else {
    signal.addEventListener("abort", onRequestAbort, { once: true });
  }

  const stream = new ReadableStream<Uint8Array>({
    async start(controller) {
      let lastKey = "";
      let reachedTerminal = false;
      let errored = false;

      try {
        for (let attempt = 0; attempt < maxPolls && !streamAbort.signal.aborted; attempt++) {
          let upstream: Response;
          try {
            upstream = await fetchPaymentsApi({
              method: "GET",
              path: `/v1/payments/${encodeURIComponent(id)}`,
              signal: streamAbort.signal,
            });
          } catch {
            if (!streamAbort.signal.aborted) {
              safeEnqueue(
                controller,
                streamAbort.signal,
                encodeSse("stream_error", {
                  code: "upstream_unavailable",
                  detail: "payments-api is temporarily unreachable",
                }),
              );
              errored = true;
            }
            break;
          }

          if (!upstream.ok) {
            await upstream.body?.cancel();
            safeEnqueue(
              controller,
              streamAbort.signal,
              encodeSse("stream_error", {
                code: upstream.status === 404 ? "not_found" : "upstream_error",
                status: upstream.status,
                detail:
                  upstream.status === 404
                    ? "payment record was not found"
                    : `payments-api returned HTTP ${upstream.status}`,
              }),
            );
            errored = true;
            break;
          }

          const rawText = await readBoundedText(upstream.body, MAX_UPSTREAM_BODY_BYTES);
          let payment: Payment | null = null;
          if (rawText !== null) {
            try {
              payment = JSON.parse(rawText) as Payment;
            } catch {
              payment = null;
            }
          }
          if (!payment || typeof payment.status !== "string") {
            safeEnqueue(
              controller,
              streamAbort.signal,
              encodeSse("stream_error", {
                code: "upstream_invalid_response",
                detail: "payments-api returned an invalid payment payload",
              }),
            );
            errored = true;
            break;
          }

          const changeKey = `${payment.status}:${payment.updated_at}`;
          if (changeKey !== lastKey) {
            lastKey = changeKey;
            if (!safeEnqueue(controller, streamAbort.signal, encodeSse("status", payment))) {
              break;
            }
          }

          if (isTerminalPaymentStatus(payment.status)) {
            safeEnqueue(
              controller,
              streamAbort.signal,
              encodeSse("complete", { id: payment.id, status: payment.status }),
            );
            reachedTerminal = true;
            break;
          }

          if (attempt + 1 < maxPolls) {
            await sleep(pollIntervalMs, streamAbort.signal);
          }
        }

        if (!reachedTerminal && !errored && !streamAbort.signal.aborted) {
          safeEnqueue(
            controller,
            streamAbort.signal,
            encodeSse("timeout", {
              id,
              detail: "Live stream window elapsed before payment reached a terminal state.",
            }),
          );
        }
      } finally {
        signal.removeEventListener("abort", onRequestAbort);
        try {
          controller.close();
        } catch {
          // Stream was already closed by the consumer.
        }
      }
    },
    cancel() {
      streamAbort.abort();
    },
  });

  return new Response(stream, {
    status: 200,
    headers: {
      "Content-Type": "text/event-stream; charset=utf-8",
      "Cache-Control": "no-cache, no-transform",
      "X-Accel-Buffering": "no",
    },
  });
}
