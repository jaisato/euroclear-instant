import { parseJsonSafe } from "@/lib/http";
import {
  extractValidTraceparent,
  isValidUuid,
  mapUpstreamFailure,
  problemResponse,
  readBoundedJsonObject,
  relayJsonResponse,
} from "@/lib/upstream";

describe("upstream helpers", () => {
  it("validates strict canonical UUID format without whitespace", () => {
    expect(isValidUuid("11111111-1111-4111-8111-111111111111")).toBe(true);
    expect(isValidUuid(" 11111111-1111-4111-8111-111111111111 ")).toBe(false);
    expect(isValidUuid("not-a-uuid")).toBe(false);
    expect(isValidUuid("../admin")).toBe(false);
  });

  it("validates W3C traceparent headers strictly", () => {
    const valid = new Request("http://localhost/test", {
      headers: { traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" },
    });
    expect(extractValidTraceparent(valid)).toBe(
      "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
    );

    const invalid = new Request("http://localhost/test", {
      headers: { traceparent: "invalid-trace-header" },
    });
    expect(extractValidTraceparent(invalid)).toBeUndefined();
  });

  it("formats RFC 9457 Problem Details across standard HTTP statuses", async () => {
    for (const [status, title] of [
      [400, "Bad Request"],
      [403, "Forbidden"],
      [404, "Not Found"],
      [409, "Conflict"],
      [413, "Payload Too Large"],
      [422, "Unprocessable Entity"],
      [502, "Bad Gateway"],
      [503, "Service Unavailable"],
      [504, "Gateway Timeout"],
      [418, "Error"],
    ] as const) {
      const res = problemResponse(status, "test_code", "detail");
      expect(res.status).toBe(status);
      expect(res.headers.get("content-type")).toContain("application/problem+json");
      expect(res.headers.get("cache-control")).toBe("no-store");
      await expect(res.json()).resolves.toMatchObject({ status, title, code: "test_code" });
    }
  });

  it("rejects oversized JSON request bodies with 413 Payload Too Large", async () => {
    const big = JSON.stringify({ data: "x".repeat(256) });
    const req = new Request("http://localhost/test", { method: "POST", body: big });
    const res = await readBoundedJsonObject(req, 64);
    expect(res.ok).toBe(false);
    if (!res.ok) {
      expect(res.response.status).toBe(413);
    }

    const emptyReq = new Request("http://localhost/test", { method: "POST" });
    const emptyRes = await readBoundedJsonObject(emptyReq, 64);
    expect(emptyRes.ok).toBe(false);
    if (!emptyRes.ok) {
      expect(emptyRes.response.status).toBe(400);
    }
  });

  it("relays upstream JSON body and allow-listed headers, rejecting 3xx, HTML, and oversized replies", async () => {
    const upstream = new Response(JSON.stringify({ ok: true }), {
      status: 201,
      headers: {
        "Content-Type": "application/json; charset=utf-8",
        "Idempotent-Replay": "true",
        "X-Internal-Secret": "should-not-leak",
      },
    });

    const relayed = await relayJsonResponse(upstream, ["Idempotent-Replay", "X-Missing"]);
    expect(relayed.status).toBe(201);
    expect(relayed.headers.get("content-type")).toBe("application/json");
    expect(relayed.headers.get("idempotent-replay")).toBe("true");
    expect(relayed.headers.get("x-internal-secret")).toBeNull();
    expect(relayed.headers.get("cache-control")).toBe("no-store");
    await expect(relayed.json()).resolves.toEqual({ ok: true });

    const redirect = new Response(null, { status: 302, headers: { Location: "http://evil" } });
    expect((await relayJsonResponse(redirect)).status).toBe(502);

    const htmlErr = new Response("<html>502</html>", {
      status: 502,
      headers: { "Content-Type": "text/html" },
    });
    expect((await relayJsonResponse(htmlErr)).status).toBe(502);

    const noType = new Response("{}");
    noType.headers.delete("content-type");
    expect((await relayJsonResponse(noType)).status).toBe(502);

    const oversized = new Response(JSON.stringify({ blob: "a".repeat(200) }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
    expect((await relayJsonResponse(oversized, [], 32)).status).toBe(502);
  });

  it("maps TimeoutError to 504 and generic transport errors to 502", async () => {
    const timeoutRes = mapUpstreamFailure(new DOMException("timed out", "TimeoutError"));
    expect(timeoutRes.status).toBe(504);
    await expect(timeoutRes.json()).resolves.toMatchObject({ code: "upstream_timeout" });

    const netRes = mapUpstreamFailure(new TypeError("fetch failed"));
    expect(netRes.status).toBe(502);
    await expect(netRes.json()).resolves.toMatchObject({ code: "upstream_unavailable" });

    await expect(parseJsonSafe(new Response("<html>bad gateway</html>"))).resolves.toEqual({});
  });
});
