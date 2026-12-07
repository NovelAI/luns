import { defineConfig } from "vite";

// The renderer loads from file:// when packaged, so asset paths must be relative.
export default defineConfig({
  base: "./",
  build: {
    outDir: "dist",
    emptyOutDir: true,
    target: "chrome140",
    chunkSizeWarningLimit: 8000,
    sourcemap: true,
  },
  worker: { format: "es" },
  // The dev server pre-bundles CommonJS dependencies only when the page's own imports reach them.
  // path-browserify is reached only from the monaco-yaml worker, so it is listed here.
  optimizeDeps: { include: ["path-browserify"] },
  server: { port: 5199, strictPort: true, host: "127.0.0.1" },
});
