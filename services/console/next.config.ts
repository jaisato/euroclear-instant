import type { NextConfig } from "next";

const nextConfig: NextConfig = {
  // Self-contained server bundle for small, non-root container images.
  output: "standalone",
  reactStrictMode: true,
  poweredByHeader: false,
};

export default nextConfig;
