// Stage layouts (V1 BIGSCREEN_PAGES ids; backend internal/players/layout.go
// is the authority and the pre-flight checks every stored order against
// it). Production code: no sample data here.
export interface Layout {
  id: string;
  kind: "match" | "tournament";
  teamSize: number;
  groups: number[][];
}

export const LAYOUTS: Layout[] = [
  { id: "match-5v5", kind: "match", teamSize: 5, groups: [[1, 2]] },
  // tournament-6: V1 used 4 per team; the Owner uses it for 3-player squads
  // (Delta Force / Arena Breakout), so the V2 layout is 6 teams × 3.
  { id: "tournament-6", kind: "tournament", teamSize: 3, groups: [[1, 2, 3], [4, 5, 6]] },
  { id: "tournament-64-2layer", kind: "tournament", teamSize: 4, groups: [[9, 10, 11, 12, 13, 14, 15, 16], [1, 2, 3, 4, 5, 6, 7, 8]] },
  { id: "tournament-64-233", kind: "tournament", teamSize: 4, groups: [[11, 12, 13, 14, 15, 16], [5, 6, 7, 8, 9, 10], [1, 2, 3, 4]] },
  { id: "tournament-64-332", kind: "tournament", teamSize: 4, groups: [[13, 14, 15, 16], [7, 8, 9, 10, 11, 12], [1, 2, 3, 4, 5, 6]] },
];

export function findLayout(id: string | null | undefined): Layout | null {
  return LAYOUTS.find((l) => l.id === id) ?? null;
}

// The configured team order is used only when it is this layout's rows
// with the teams permuted; otherwise the physical default order (the
// backend pre-flight refuses anything else).
export function rowsFor(layout: Layout, groups?: number[][] | null): number[][] {
  if (!groups || groups.length !== layout.groups.length) return layout.groups;
  const want = new Set(layout.groups.flat());
  for (const [i, r] of groups.entries()) {
    if (r.length !== layout.groups[i]?.length) return layout.groups;
    for (const t of r) {
      if (!want.delete(t)) return layout.groups;
    }
  }
  return groups;
}

export function teamName(team: number): string {
  return `TEAM ${String(team).padStart(2, "0")}`;
}
