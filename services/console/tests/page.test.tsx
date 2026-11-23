import { render, screen, within } from "@testing-library/react";
import { renderToStaticMarkup } from "react-dom/server";
import RootLayout, { metadata } from "@/app/layout";
import HomePage from "@/app/page";

describe("HomePage", () => {
  it("renders the product headline and the four capabilities", () => {
    render(<HomePage />);

    expect(screen.getByRole("heading", { level: 1, name: "EuroClear Instant" })).toBeInTheDocument();
    const list = screen.getByRole("list", { name: "Capabilities" });
    expect(within(list).getAllByRole("listitem")).toHaveLength(4);
    expect(within(list).getByText("Verification of Payee")).toBeInTheDocument();
  });

  it("shows environment, version and the non-affiliation disclaimer", () => {
    vi.stubEnv("APP_ENV", "test");
    vi.stubEnv("APP_VERSION", "0.1.0");
    try {
      render(<HomePage />);
      expect(screen.getByText(/test · v0\.1\.0/)).toBeInTheDocument();
      expect(screen.getByText(/not affiliated with Euroclear/)).toBeInTheDocument();
    } finally {
      vi.unstubAllEnvs();
    }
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
