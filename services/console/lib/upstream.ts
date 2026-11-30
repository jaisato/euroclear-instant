import { getServiceInfo } from "@/lib/config";
import type { ProblemDetails } from "@/lib/types";

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const TRACEPARENT_RE = /^[0-9a-f]{2}-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$/;
const DEFAULT_UPSTREAM_TIMEOUT_MS = 5_000;
export const MAX_REQUEST_BODY_BYTES = 64 * 1024;
export const MAX_UPSTREAM_BODY_BYTES = 256 * 1024;

export function isValidUuid(value: string): boolean {
  return UUID_RE.test(value);
}

export function extractValidTraceparent(request: Request): string | undefined {
  const raw = request.headers.get("traceparent")?.trim();
  if (!raw || !TRACEPARENT_RE.test(raw)) {
    return undefined;
  }
  return raw;
}

export function problemResponse(status: number, code: string, detail: string): Response {
  const body: ProblemDetails = {
    type: `https://euroclear-instant.jasato.com/problems/${code}`,
    title: statusTitle(status),
    status,
    code,
    detail,
  };
  return Response.json(body, {
    status,
    headers: {
      "Content-Type": "application/problem+json",
      "Cache-Control": "no-store",
    },
  });
}

function statusTitle(status: number): string {
  switch (status) {
    case 400:
      return "Bad Request";
    case 403:
      return "Forbidden";
    case 404:
      return "Not Found";
    case 409:
      return "Conflict";
    case 413:
      return "Payload Too Large";
    case 422:
      return "Unprocessable Entity";
    case 502:
      return "Bad Gateway";
    case 503:
      return "Service Unavailable";
    case 504:
      return "Gateway Timeout";
    default:
      return "Error";
  }
}

export type BoundedJsonResult =
  | { ok: true; data: Record<string, unknown> }
  | { ok: false; response: Response };

/** Reads a JSON object request body with a hard byte ceiling (default 64 KiB). */
export async function readBoundedJsonObject(
  request: Request,
  maxBytes: number = MAX_REQUEST_BODY_BYTES,
): Promise<BoundedJsonResult> {
  const text = await readBoundedText(request.body, maxBytes);
  if (text === null) {
    return {
      ok: false,
      response: problemResponse(413, "payload_too_large", "request body exceeds maximum size"),
    };
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    return {
      ok: false,
      response: problemResponse(400, "invalid_json", "request body must be valid JSON"),
    };
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    return {
      ok: false,
      response: problemResponse(400, "invalid_json", "request body must be a JSON object"),
    };
  }
  return { ok: true, data: parsed as Record<string, unknown> };
}

export async function readBoundedText(
  body: ReadableStream<Uint8Array> | null,
  maxBytes: number,
): Promise<string | null> {
  if (!body) {
    return "";
  }
  const reader = body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) {
        break;
      }
      total += value.byteLength;
      if (total > maxBytes) {
        await reader.cancel();
        return null;
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }
  const combined = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    combined.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return new TextDecoder().decode(combined);
}

export type ProxyOptions = {
  method: "GET" | "POST" | "PUT";
  path: string;
  body?: unknown;
  headers?: Record<string, string>;
  timeoutMs?: number;
  signal?: AbortSignal;
};

/**
 * Calls the internal payments-api service from server-side BFF route handlers.
 * Never exposes internal upstream hostnames or raw network errors to clients.
 */
export async function fetchPaymentsApi(opts: ProxyOptions): Promise<Response> {
  const { apiBaseUrl } = getServiceInfo();
  const url = `${apiBaseUrl}${opts.path}`;
  const timeoutSignal = AbortSignal.timeout(opts.timeoutMs ?? DEFAULT_UPSTREAM_TIMEOUT_MS);
  const signal = opts.signal ? AbortSignal.any([opts.signal, timeoutSignal]) : timeoutSignal;

  const headers: Record<string, string> = {
    Accept: "application/json",
    ...opts.headers,
  };
  let payload: string | undefined;
  if (opts.body !== undefined) {
    headers["Content-Type"] = "application/json";
    payload = JSON.stringify(opts.body);
  }

  return fetch(url, {
    method: opts.method,
    headers,
    body: payload,
    cache: "no-store",
    redirect: "manual",
    signal,
  });
}

function isJsonMediaType(raw: string | null): boolean {
  if (!raw) {
    return false;
  }
  const mediaType = raw.split(";")[0]?.trim().toLowerCase() ?? "";
  return mediaType === "application/json" || mediaType === "application/problem+json";
}

/**
 * Copies a bounded JSON or Problem+JSON response from payments-api into a clean
 * Next.js Response with no-store caching and allow-listed headers.
 * Rejects unexpected redirects (3xx), oversized payloads, or non-JSON gateway pages.
 */
export async function relayJsonResponse(
  upstream: Response,
  forwardHeaders: readonly string[] = [],
  maxBytes: number = MAX_UPSTREAM_BODY_BYTES,
): Promise<Response> {
  if (upstream.status >= 300 && upstream.status < 400) {
    await upstream.body?.cancel();
    return problemResponse(502, "upstream_invalid_response", "unexpected redirect from payments-api");
  }

  const rawContentType = upstream.headers.get("content-type");
  if (!isJsonMediaType(rawContentType)) {
    await upstream.body?.cancel();
    return problemResponse(
      502,
      "upstream_invalid_response",
      "payments-api returned a non-JSON response",
    );
  }

  const text = await readBoundedText(upstream.body, maxBytes);
  if (text === null) {
    return problemResponse(
      502,
      "upstream_invalid_response",
      "payments-api response exceeded maximum allowed size",
    );
  }

  const contentType = rawContentType!.split(";")[0]!.trim().toLowerCase();
  const outHeaders = new Headers({
    "Content-Type": contentType,
    "Cache-Control": "no-store",
  });
  for (const name of forwardHeaders) {
    const value = upstream.headers.get(name);
    if (value) {
      outHeaders.set(name, value);
    }
  }
  return new Response(text, {
    status: upstream.status,
    headers: outHeaders,
  });
}

export function mapUpstreamFailure(err: unknown): Response {
  if (err instanceof DOMException && err.name === "TimeoutError") {
    return problemResponse(504, "upstream_timeout", "payments-api did not respond in time");
  }
  return problemResponse(502, "upstream_unavailable", "payments-api is temporarily unreachable");
}
