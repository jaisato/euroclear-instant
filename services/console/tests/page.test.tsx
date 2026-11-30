import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { renderToStaticMarkup } from "react-dom/server";
import RootLayout, { metadata } from "@/app/layout";
import HomePage from "@/app/page";

describe("HomePage & ConsoleShell", () => {
  it("renders product header, disclaimer, runtime metadata, and never leaks PAYMENTS_API_URL", () => {
    vi.stubEnv("APP_ENV", "test");
    vi.stubEnv("APP_VERSION", "0.4.0");
    vi.stubEnv("PAYMENTS_API_URL", "http://secret-internal-payments-api:8080");
    try {
      const element = HomePage();
      expect(element.props.info).toEqual({ environment: "test", version: "0.4.0" });
      expect("apiBaseUrl" in element.props.info).toBe(false);

      const { container } = render(element);
      expect(screen.getByRole("heading", { level: 1, name: "EuroClear Instant" })).toBeInTheDocument();
      expect(
        screen.getByRole("heading", { level: 2, name: "SEPA Instant Transfer Simulator" }),
      ).toBeInTheDocument();
      expect(screen.getByText(/test · v0\.4\.0/)).toBeInTheDocument();
      expect(container.innerHTML).not.toContain("secret-internal-payments-api");
    } finally {
      vi.unstubAllEnvs();
    }
  });

  it("supports WAI-ARIA keyboard navigation across console tabs without unmounting simulator", async () => {
    const user = userEvent.setup();
    render(<HomePage />);

    const transferTab = screen.getByRole("tab", { name: "Transfer Simulator" });
    const faultsTab = screen.getByRole("tab", { name: "Fault Injection & Timeline" });
    const auditTab = screen.getByRole("tab", { name: "Ledger, Fraud & Reconciliation" });

    // Edit remittance info so we can prove state survives tab switches
    const remittance = screen.getByLabelText("Remittance Information (optional)");
    await user.clear(remittance);
    await user.type(remittance, "Preserve me");

    transferTab.focus();
    await user.keyboard("{ArrowRight}");
    expect(faultsTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tabpanel", { name: "Fault Injection & Timeline" })).toBeVisible();

    await user.keyboard("{End}");
    expect(auditTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tabpanel", { name: "Ledger, Fraud & Reconciliation" })).toBeVisible();

    await user.keyboard("{ArrowLeft}");
    expect(faultsTab).toHaveAttribute("aria-selected", "true");

    await user.keyboard("{Home}");
    expect(transferTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByLabelText("Remittance Information (optional)")).toHaveValue("Preserve me");

    await user.keyboard("{Escape}");
    expect(transferTab).toHaveAttribute("aria-selected", "true");

    await user.click(auditTab);
    expect(auditTab).toHaveAttribute("aria-selected", "true");
  });
});

describe("RootLayout", () => {
  it("wraps children in an English html document", () => {
    const html = renderToStaticMarkup(
      <RootLayout>
        <p>child</p>
      </RootLayout>,
    );
    expect(html).toMatch(/^<html lang="en">/);
    expect(html).toContain("<body><p>child</p></body>");
    expect(metadata.title).toContain("EuroClear Instant");
  });
});
