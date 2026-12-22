import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// Build output is embedded by the Go binary (internal/web). emptyOutDir wipes
// dist/.keep; the npm "postbuild" script recreates it.
export default defineConfig({
  plugins: [react()],
  build: {
    outDir: "../internal/web/dist",
    emptyOutDir: true,
    assetsInlineLimit: 0,
  },
  server: {
    host: "127.0.0.1",
    port: 7421,
    strictPort: true,
    proxy: {
      "/api": { target: "http://127.0.0.1:7420", changeOrigin: false },
      "/auth": { target: "http://127.0.0.1:7420", changeOrigin: false },
    },
  },
  preview: { host: "127.0.0.1", port: 7421, strictPort: true },
});
