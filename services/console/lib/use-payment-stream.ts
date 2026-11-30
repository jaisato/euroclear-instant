"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import { formatEurMinor } from "@/lib/format";
import { isTerminalPaymentStatus, type Payment, type TimelineEntry } from "@/lib/types";

export type StreamState = "idle" | "connecting" | "streaming" | "closed" | "error";

function computeElapsedMs(payment: Payment, fallbackStartMs: number, nowMs: number): number {
  const createdMs = Date.parse(payment.created_at);
  const startMs = Number.isFinite(createdMs) ? createdMs : fallbackStartMs;
  if (isTerminalPaymentStatus(payment.status)) {
    const updatedMs = Date.parse(payment.updated_at);
    const endMs = Number.isFinite(updatedMs) ? updatedMs : nowMs;
    return Math.max(0, endMs - startMs);
  }
  return Math.max(0, nowMs - startMs);
}

export function usePaymentStream() {
  const [payment, setPayment] = useState<Payment | null>(null);
  const [timeline, setTimeline] = useState<TimelineEntry[]>([]);
  const [streamState, setStreamState] = useState<StreamState>("idle");
  const [streamError, setStreamError] = useState<string | null>(null);
  const [elapsedMs, setElapsedMs] = useState(0);
  const [idempotentReplay, setIdempotentReplay] = useState(false);
  const [refreshing, setRefreshing] = useState(false);

  const eventSourceRef = useRef<EventSource | null>(null);
  const timerRef = useRef<ReturnType<typeof setInterval> | null>(null);
  const paymentRef = useRef<Payment | null>(null);

  const closeStream = useCallback(() => {
    if (eventSourceRef.current) {
      eventSourceRef.current.close();
      eventSourceRef.current = null;
    }
    if (timerRef.current) {
      clearInterval(timerRef.current);
      timerRef.current = null;
    }
  }, []);

  useEffect(() => closeStream, [closeStream]);

  const applyPaymentUpdate = useCallback((next: Payment, note: string, fallbackStartMs: number) => {
    paymentRef.current = next;
    setPayment(next);
    setElapsedMs(computeElapsedMs(next, fallbackStartMs, Date.now()));
    setTimeline((prev) => {
      const key = `${next.status}:${next.updated_at}`;
      if (prev.some((item) => item.id === key)) {
        return prev;
      }
      return [
        ...prev,
        {
          id: key,
          status: next.status,
          timestamp: next.updated_at,
          note,
        },
      ];
    });
  }, []);

  const reset = useCallback(() => {
    closeStream();
    paymentRef.current = null;
    setPayment(null);
    setTimeline([]);
    setStreamState("idle");
    setStreamError(null);
    setElapsedMs(0);
    setIdempotentReplay(false);
    setRefreshing(false);
  }, [closeStream]);

  const trackPayment = useCallback(
    (created: Payment, replay: boolean) => {
      closeStream();
      const startedAt = Date.now();
      paymentRef.current = created;
      setIdempotentReplay(replay);
      setPayment(created);
      setElapsedMs(computeElapsedMs(created, startedAt, startedAt));
      setStreamError(null);
      setTimeline([
        {
          id: `${created.status}:${created.updated_at}`,
          status: created.status,
          timestamp: created.updated_at,
          note: `Liquidity hold created (${formatEurMinor(created.amount_minor)})`,
        },
      ]);

      if (isTerminalPaymentStatus(created.status) || typeof EventSource === "undefined") {
        setStreamState("closed");
        return;
      }

      setStreamState("connecting");
      timerRef.current = setInterval(() => {
        const current = paymentRef.current;
        if (current) {
          setElapsedMs(computeElapsedMs(current, startedAt, Date.now()));
        }
      }, 150);

      const es = new EventSource(`/api/payments/${encodeURIComponent(created.id)}/stream`);
      eventSourceRef.current = es;

      es.onopen = () => {
        if (eventSourceRef.current !== es) return;
        setStreamState("streaming");
      };

      es.addEventListener("status", (event) => {
        if (eventSourceRef.current !== es) return;
        let next: Payment;
        try {
          next = JSON.parse((event as MessageEvent<string>).data) as Payment;
        } catch {
          return;
        }
        applyPaymentUpdate(next, `Payment transitioned to ${next.status}`, startedAt);
        if (isTerminalPaymentStatus(next.status)) {
          setStreamState("closed");
          closeStream();
        }
      });

      es.addEventListener("complete", () => {
        if (eventSourceRef.current !== es) return;
        setStreamState("closed");
        closeStream();
      });

      es.addEventListener("timeout", (event) => {
        if (eventSourceRef.current !== es) return;
        let detail = "Live stream window elapsed before payment reached a terminal state.";
        try {
          const parsed = JSON.parse((event as MessageEvent<string>).data) as { detail?: string };
          if (parsed.detail) detail = parsed.detail;
        } catch {
          // Use default detail
        }
        setStreamState("closed");
        setStreamError(detail);
        closeStream();
      });

      es.addEventListener("stream_error", (event) => {
        if (eventSourceRef.current !== es) return;
        let detail = "Live SSE stream reported an upstream error.";
        try {
          const parsed = JSON.parse((event as MessageEvent<string>).data) as { detail?: string };
          if (parsed.detail) detail = parsed.detail;
        } catch {
          // Use default detail
        }
        setStreamState("error");
        setStreamError(detail);
        closeStream();
      });

      es.addEventListener("error", () => {
        if (eventSourceRef.current !== es) return;
        setStreamState("error");
        setStreamError("Live SSE stream interrupted. Use Refresh status to inspect latest state.");
        closeStream();
      });
    },
    [applyPaymentUpdate, closeStream],
  );

  const refreshPayment = useCallback(async () => {
    const current = paymentRef.current;
    if (!current) {
      return;
    }
    setRefreshing(true);
    try {
      const res = await fetch(`/api/payments/${encodeURIComponent(current.id)}`, {
        cache: "no-store",
      });
      if (!res.ok) {
        setStreamError(`Failed to refresh payment status (HTTP ${res.status}).`);
        return;
      }
      const next = (await res.json()) as Payment;
      setStreamError(null);
      applyPaymentUpdate(next, `Refreshed status: ${next.status}`, Date.now());
      if (isTerminalPaymentStatus(next.status)) {
        setStreamState("closed");
        closeStream();
      }
    } catch {
      setStreamError("Could not reach payments API to refresh status.");
    } finally {
      setRefreshing(false);
    }
  }, [applyPaymentUpdate, closeStream]);

  return {
    payment,
    timeline,
    streamState,
    streamError,
    elapsedMs,
    idempotentReplay,
    refreshing,
    trackPayment,
    refreshPayment,
    reset,
  };
}
