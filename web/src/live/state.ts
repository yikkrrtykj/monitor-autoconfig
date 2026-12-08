// Display state of a value or element (UI-DESIGN-SYSTEM 3.2). Unknown and
// unconfigured are never healthy (D-R02).
export type State = "normal" | "degraded" | "critical" | "stale" | "unknown" | "unconfigured";
