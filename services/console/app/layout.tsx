import type { Metadata } from "next";
import type { ReactNode } from "react";
import "./globals.css";

export const metadata: Metadata = {
  title: "EuroClear Instant — SEPA Instant simulator",
  description:
    "Simulate SEPA Instant transfers with Verification of Payee, inject bank delays and audit the double-entry ledger.",
};

export default function RootLayout({ children }: Readonly<{ children: ReactNode }>) {
  return (
    <html lang="en">
      <body>{children}</body>
    </html>
  );
}
