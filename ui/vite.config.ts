import { readFileSync } from "node:fs";
import type { ClientRequest } from "node:http";
import tailwindcss from "@tailwindcss/vite";
import react from "@vitejs/plugin-react";
import { defineConfig } from "vitest/config";
import { securityHeaders } from "./security-headers.ts";

// Development only: the dev and preview servers forward admin API calls to a local
// instance. Sign-in isn't built on the server yet, so for /api/ the proxy adds the admin
// token itself. The token stays in this Node process and never reaches the browser.
const adminUrl = process.env.NEXUS_ADMIN_URL ?? "http://127.0.0.1:4751";

function adminToken(): string {
  const file = process.env.NEXUS_ADMIN_TOKEN_FILE;
  if (file) {
    try {
      return readFileSync(file, "utf8").trim();
    } catch {
      return ""; // The instance may not have created it yet. The request then gets a 401.
    }
  }
  return process.env.NEXUS_ADMIN_TOKEN ?? "";
}

const proxy = {
  "/health": { target: adminUrl, changeOrigin: true },
  "/ready": { target: adminUrl, changeOrigin: true },
  "/api/": {
    target: adminUrl,
    changeOrigin: true,
    configure: (server: { on: (event: "proxyReq", listener: (req: ClientRequest) => void) => void }) => {
      server.on("proxyReq", (req) => {
        req.removeHeader("Authorization");
        req.removeHeader("Cookie");
        const token = adminToken();
        if (token) req.setHeader("Authorization", `Bearer ${token}`);
      });
    },
  },
};

export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: {
    // Fonts and icons must be files, because the CSP refuses data: URLs.
    assetsInlineLimit: 0,
    modulePreload: { polyfill: false },
    sourcemap: false,
  },
  server: { host: "127.0.0.1", proxy },
  preview: { host: "127.0.0.1", proxy, headers: securityHeaders },
  test: {
    environment: "jsdom",
    setupFiles: ["src/test/setup.ts"],
    include: ["src/**/*.test.{ts,tsx}"],
    restoreMocks: true,
    unstubEnvs: true,
    coverage: {
      provider: "v8",
      include: ["src/**/*.{ts,tsx}"],
      exclude: ["src/**/*.test.{ts,tsx}", "src/test/**"],
      reporter: ["text", "json-summary"],
      thresholds: { lines: 100, branches: 100, functions: 100, statements: 100 },
    },
  },
});
