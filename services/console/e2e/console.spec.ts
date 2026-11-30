import { expect, test } from "@playwright/test";

test.describe("EuroClear Instant Console E2E smoke", () => {
  test("verifies security headers and live EPC VoP MTCH, CMTC, and NMTC flows", async ({ page }) => {
    const response = await page.goto("/");
    expect(response).not.toBeNull();
    expect(response!.status()).toBe(200);
    expect(response!.headers()["content-security-policy"]).toContain("default-src 'self'");
    expect(response!.headers()["x-frame-options"]).toBe("DENY");

    await expect(page.getByRole("heading", { level: 1, name: "EuroClear Instant" })).toBeVisible();

    // 1. Default preset: MTCH on María García López
    await page.getByRole("button", { name: /1\. Verify Payee/i }).click();
    await expect(page.getByText(/MTCH — Match/i)).toBeVisible();
    await expect(page.getByRole("button", { name: /2\. Authorise/i })).toBeEnabled();

    // 2. CMTC preset: Maria Garcia -> suggests María García López
    await page.getByRole("button", { name: /Close Match \(CMTC\)/i }).click();
    await page.getByRole("button", { name: /1\. Verify Payee/i }).click();
    await expect(page.getByText(/CMTC — Close Match/i)).toBeVisible();
    await expect(page.getByRole("button", { name: "Use suggested name" })).toBeVisible();
    await expect(page.getByRole("button", { name: /2\. Authorise/i })).toBeDisabled();

    // 3. NMTC preset: Max Mustermann -> liability checkbox required
    await page.getByRole("button", { name: /Name Mismatch \(NMTC\)/i }).click();
    await page.getByRole("button", { name: /1\. Verify Payee/i }).click();
    await expect(page.getByText(/NMTC — No Match/i)).toBeVisible();
    await expect(page.getByRole("button", { name: /2\. Authorise/i })).toBeDisabled();
    await page.getByRole("checkbox").check();
    await expect(page.getByRole("button", { name: /2\. Authorise/i })).toBeEnabled();
  });

  test("injects receiving-bank fault, resets cleanly, and runs live ledger audit + reconciliation", async ({
    page,
  }) => {
    await page.goto("/");

    // Fault Injection tab -> arm timeout_12s -> reset back to accept
    await page.getByRole("tab", { name: "Fault Injection & Timeline" }).click();
    await expect(page.getByText("Active: accept")).toBeVisible();

    await page.getByRole("button", { name: "12s Timeout (pacs.004)" }).click();
    await expect(page.getByText("Active: timeout_12s")).toBeVisible();
    await expect(page.getByText("pacs.028 + pacs.004")).toBeVisible();

    await page.getByRole("button", { name: "Reset Simulator" }).click();
    await expect(page.getByText("Active: accept")).toBeVisible();

    // Ledger, Fraud & Reconciliation tab -> verify zero-sum invariants & clean reconciliation
    await page.getByRole("tab", { name: "Ledger, Fraud & Reconciliation" }).click();
    await expect(page.getByText(/Invariants OK \(Zero-Sum\)/)).toBeVisible();

    await page.getByRole("button", { name: "Run Reconciliation Now" }).click();
    await expect(page.getByText(/Clean · 0 breaks/)).toBeVisible();
  });
});
