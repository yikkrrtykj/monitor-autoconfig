import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import { fileURLToPath, URL } from "node:url";

// The build goes to dist/app (dist/.gitkeep stays tracked so the Go
// embed never lacks its directory) and is embedded into the Go binary (web/embed.go): every asset is
// local, no CDN, no external font or translation request at runtime.
export default defineConfig({
  plugins: [react()],
  resolve: { alias: { "@": fileURLToPath(new URL("./src", import.meta.url)) } },
  build: { outDir: "dist/app", emptyOutDir: true, sourcemap: false, assetsInlineLimit: 0 },
  server: { proxy: { "/api": "http://127.0.0.1:8080" } },
});
