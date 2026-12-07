import { createContext, useContext, useMemo, type ReactNode } from "react";
import { SCENARIOS, fixture, type Fixture, type ScenarioId } from "./fixtures";

// The replay scenario (fixture state matrix) is chosen in the URL
// (?scenario=…), so a screenshot or review link names its exact state.
const Ctx = createContext<Fixture | null>(null);

export function isScenario(s: string | null): s is ScenarioId {
  return !!s && (SCENARIOS as string[]).includes(s);
}

export function FixtureProvider({ scenario, workspace, children }: { scenario: ScenarioId; workspace: string; children: ReactNode }) {
  const f = useMemo(() => fixture(scenario, workspace), [scenario, workspace]);
  return <Ctx.Provider value={f}>{children}</Ctx.Provider>;
}

export function useFixture(): Fixture {
  const f = useContext(Ctx);
  if (!f) throw new Error("FixtureProvider missing");
  return f;
}
