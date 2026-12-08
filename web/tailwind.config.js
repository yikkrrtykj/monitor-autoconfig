/** @type {import('tailwindcss').Config} */
export default {
  content: ["./index.html", "./src/**/*.{ts,tsx}"],
  darkMode: "class",
  theme: {
    extend: {
      colors: {
        // UI-DESIGN-SYSTEM 3.1 neutral layers and six-state colours.
        bg: { 0: "#0B0E14", 1: "#12161F", 2: "#181E2A", 3: "#232B3A" },
        state: {
          normal: "#10B981",
          degraded: "#F59E0B",
          critical: "#EF4444",
          stale: "#8B5CF6",
          unknown: "#64748B",
          unconfigured: "#94A3B8",
        },
      },
      borderRadius: { DEFAULT: "4px", md: "6px" },
      fontFamily: {
        sans: ["system-ui", "-apple-system", "Segoe UI", "Noto Sans SC", "PingFang SC", "Microsoft YaHei", "sans-serif"],
        mono: ["ui-monospace", "SFMono-Regular", "Menlo", "Consolas", "monospace"],
      },
    },
  },
  plugins: [],
};
