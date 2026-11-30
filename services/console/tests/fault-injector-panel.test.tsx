import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { FaultInjectorPanel } from "@/components/FaultInjectorPanel";
import type { FaultPolicy } from "@/lib/types";

const server = setupServer();

beforeAll(() => server.listen({ onUnhandledFrame: "error" }));
afterEach(() => server.resetHandlers());
afterAll(() => server.close());

describe("FaultInjectorPanel", () => {
  it("loads active fault policy, applies presets, submits custom policy, and resets simulator", async () => {
    const user = userEvent.setup();
    let current: FaultPolicy = {
      mode: "accept",
      latency_ms: 0,
      reject_code: "AC04",
      failure_rate: 0,
      seed: 42,
      by_bic: { COBADEFFXXX: { mode: "delay", latency_ms: 200 } },
    };
    server.use(
      http.get("*/api/faults", () => HttpResponse.json(current)),
      http.put("*/api/faults", async ({ request }) => {
        current = (await request.json()) as FaultPolicy;
        return HttpResponse.json(current);
      }),
      http.post("*/api/faults/reset", () => {
        current = { mode: "accept", latency_ms: 0, reject_code: "AC04", failure_rate: 0, seed: 42 };
        return HttpResponse.json(current);
      }),
    );

    render(<FaultInjectorPanel active={true} />);
    expect(await screen.findByText("Active: accept")).toBeInTheDocument();

    // Test every fault preset workflow stage mapping
    for (const [buttonName, expectedMode, expectedStageText] of [
      ["12s Timeout (pacs.004)", "timeout_12s", "pacs.028 + pacs.004"],
      ["Post-Commit Drop (pacs.028)", "drop", "pacs.028.001.05"],
      ["Partition (NOOR)", "partition", "pacs.028 -> NOOR"],
      ["Reject (AC04 Closed)", "reject", "pacs.002 RJCT"],
      ["Duplicate ACK", "duplicate_ack", "Duplicate ACCP (deduped)"],
    ] as const) {
      await user.click(screen.getByRole("button", { name: buttonName }));
      expect(await screen.findByText(`Active: ${expectedMode}`)).toBeInTheDocument();
      expect(screen.getByText(expectedStageText)).toBeInTheDocument();
    }

    // Custom form submission + client validation checks
    await user.selectOptions(screen.getByLabelText("Fault Mode"), "delay");
    const latency = screen.getByLabelText("Latency (ms)");
    await user.clear(latency);
    await user.type(latency, "99999");
    await user.click(screen.getByRole("button", { name: "Apply Fault Policy" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/between 0 and 60000/);

    await user.clear(latency);
    await user.type(latency, "1500");
    const rate = screen.getByLabelText("Failure Rate (0..1)");
    await user.clear(rate);
    await user.type(rate, "1.5");
    await user.click(screen.getByRole("button", { name: "Apply Fault Policy" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/between 0 and 1/);

    await user.clear(rate);
    await user.type(rate, "0.5");
    const code = screen.getByLabelText("ISO Reject Code");
    await user.clear(code);
    await user.type(code, "AM04");
    const seedInput = screen.getByLabelText("PRNG Seed");
    await user.clear(seedInput);
    await user.type(seedInput, "abc");
    await user.click(screen.getByRole("button", { name: "Apply Fault Policy" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/valid integer/);

    // Seed 0 must be preserved (not coerced to 42)
    await user.clear(seedInput);
    await user.type(seedInput, "0");
    await user.click(screen.getByRole("button", { name: "Apply Fault Policy" }));
    expect(await screen.findByText("Active: delay")).toBeInTheDocument();
    expect(current.seed).toBe(0);
    expect(current.by_bic).toEqual({ COBADEFFXXX: { mode: "delay", latency_ms: 200 } });

    // Reset simulator
    await user.click(screen.getByRole("button", { name: "Reset Simulator" }));
    expect(await screen.findByText(/reset to healthy accept-all policy/i)).toBeInTheDocument();
    expect(screen.getByText("Active: accept")).toBeInTheDocument();
  });

  it("surfaces HTTP and transport errors on load, update, and reset", async () => {
    const user = userEvent.setup();
    server.use(
      http.get("*/api/faults", () => HttpResponse.json({ detail: "bank down" }, { status: 502 })),
      http.put("*/api/faults", () => HttpResponse.json({ detail: "bad policy" }, { status: 422 })),
      http.post("*/api/faults/reset", () => HttpResponse.json({ detail: "reset err" }, { status: 502 })),
    );

    render(<FaultInjectorPanel active={true} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("bank down");

    await user.click(screen.getByRole("button", { name: "Apply Fault Policy" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("bad policy");

    await user.click(screen.getByRole("button", { name: "Reset Simulator" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("reset err");

    server.use(
      http.get("*/api/faults", () => HttpResponse.error()),
      http.put("*/api/faults", () => HttpResponse.error()),
      http.post("*/api/faults/reset", () => HttpResponse.error()),
    );
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/Could not reach bank-simulator/);

    await user.click(screen.getByRole("button", { name: "Apply Fault Policy" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/Could not reach bank-simulator/);

    await user.click(screen.getByRole("button", { name: "Reset Simulator" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/Could not reach bank-simulator/);
  });
});
