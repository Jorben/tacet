import type { EngineFindingState, EngineService, EngineUndoResult, TacetService } from "./types";

/** Browser/test host: nothing native exists, window operations are no-ops. */
export const mockService: TacetService = {
  host: "browser",
  async appInfo() {
    return { name: "Tacet", version: "0.0.0-dev" };
  },
  async minimiseWindow() {},
  async hideWindow() {},
  async quitApp() {},
  async openUrl(url) {
    window.open(url, "_blank", "noopener,noreferrer");
  },
  onQuitRequested() {
    return () => {};
  },
  onCloseRequested() {
    return () => {};
  },
};

/** Builds a test/preview TacetService with optional host or engine overrides. */
export function createMockService(overrides: Partial<TacetService> = {}): TacetService {
  return { ...mockService, ...overrides };
}

type ActionEntry = { kind: "decisions"; items: { id: number; keep: boolean }[] } | { kind: "manual"; finding: number };

/**
 * In-memory decision history ledger mirroring internal/review's granular write + undo semantics.
 * Shared by demo/mock engines and test fakes so EngineService unification starts from one contract.
 */
export class MockDecisionLedger {
  private stacks = new Map<string, ActionEntry[]>();
  private closed = new Set<string>();

  setClosed(job: string, closed: boolean): void {
    if (closed) this.closed.add(job);
    else this.closed.delete(job);
  }

  record(job: string, items: { id: number; keep: boolean }[]): void {
    if (this.closed.has(job)) throw new Error("DECISIONS_CLOSED");
    if (!items.length) return;
    const stack = this.stacks.get(job) ?? [];
    stack.push({ kind: "decisions", items: items.map((d) => ({ ...d })) });
    this.stacks.set(job, stack);
  }

  recordManual(job: string, finding: number): void {
    if (this.closed.has(job)) throw new Error("DECISIONS_CLOSED");
    const stack = this.stacks.get(job) ?? [];
    stack.push({ kind: "manual", finding });
    this.stacks.set(job, stack);
  }

  withdrawManual(job: string, finding: number): void {
    if (this.closed.has(job)) throw new Error("DECISIONS_CLOSED");
    const stack = this.stacks.get(job);
    if (!stack) return;
    const idx = [...stack].reverse().findIndex((e) => e.kind === "manual" && e.finding === finding);
    if (idx >= 0) stack.splice(stack.length - 1 - idx, 1);
  }

  effectiveOf(job: string): Map<number, boolean> {
    const out = new Map<number, boolean>();
    for (const entry of this.stacks.get(job) ?? []) {
      if (entry.kind === "decisions") entry.items.forEach((d) => out.set(d.id, d.keep));
      else out.set(entry.finding, false);
    }
    return out;
  }

  undo(job: string): EngineUndoResult {
    if (this.closed.has(job)) throw new Error("DECISIONS_CLOSED");
    const stack = this.stacks.get(job);
    if (!stack?.length) return { undone: false, remaining: 0 };
    const top = stack.pop()!;
    if (top.kind === "manual") {
      return { undone: true, manual: true, remaining: stack.length };
    }
    const eff = this.effectiveOf(job);
    const seen = new Set<number>();
    const findings: EngineFindingState[] = [];
    for (const d of top.items) {
      if (seen.has(d.id)) continue;
      seen.add(d.id);
      const cur = eff.get(d.id);
      findings.push({ id: d.id, decision: cur === undefined ? "" : cur ? "keep" : "redact" });
    }
    findings.sort((a, b) => a.id - b.id);
    return { undone: true, remaining: stack.length, findings };
  }

  clear(job: string): void {
    this.stacks.delete(job);
    this.closed.delete(job);
  }
}

/** Narrow EngineService subset for isolated decision-stream tests and mock wiring. */
export type DecisionEngineSlice = Pick<EngineService, "decideFinding" | "decide" | "undoDecision">;
