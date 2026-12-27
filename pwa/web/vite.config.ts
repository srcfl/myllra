import { defineConfig } from "vitest/config";

// The gateway to develop against: MYLLRA_WEB_PUBLIC_URL must be this server's address.
const gateway = process.env.MYLLRA_WEB_DEV_GATEWAY ?? "http://127.0.0.1:8788";

export default defineConfig({
  build: {
    outDir: "dist/app",
    emptyOutDir: true,
    target: ["chrome120", "firefox121", "safari17.2"],
    modulePreload: { polyfill: false },
    assetsInlineLimit: 0,
    reportCompressedSize: false,
    rollupOptions: {
      input: { app: "index.html", sw: "src/sw.ts" },
      output: { entryFileNames: (c) => (c.name === "sw" ? "sw.js" : "assets/[name]-[hash].js") },
    },
  },
  server: { host: "127.0.0.1", port: 5173, strictPort: true, proxy: Object.fromEntries(["/api", "/auth", "/push"].map((p) => [p, gateway])) },
  test: { include: ["test/**/*.test.{ts,tsx}"], environment: "node" },
});
