import react from "@vitejs/plugin-react";
import { fileURLToPath } from "node:url";
import { defineConfig } from "vitest/config";

export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: { "@": fileURLToPath(new URL("./", import.meta.url)) },
  },
  test: {
    globals: true,
    environment: "jsdom",
    setupFiles: ["./tests/setup.ts"],
    include: ["tests/**/*.test.{ts,tsx}"],
    coverage: {
      provider: "v8",
      // Count every source file so new folders can never escape the gate.
      // Keep thresholds in sync with COVERAGE_MIN in .github/workflows/ci.yml.
      include: ["**/*.{ts,tsx}"],
      exclude: [
        "**/*.d.ts",
        "**/*.config.{ts,mts,mjs}",
        "tests/**",
        "e2e/**",
        "coverage/**",
        ".next/**",
        "node_modules/**",
      ],
      reporter: ["text", "text-summary", "lcov", "json-summary"],
      thresholds: {
        lines: 95,
        statements: 95,
        functions: 95,
        branches: 90,
      },
    },
  },
});
