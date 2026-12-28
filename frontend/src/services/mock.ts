import type {
  EngineBatchGroupDecisionResult,
  EngineBatchValueGroup,
  EngineFindingState,
  EngineOutputPreview,
  EngineQuickTextHit,
  EngineQuickTextResult,
  EngineSecurityInfo,
  EngineService,
  EngineUndoResult,
  TacetService,
} from "./types";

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

/** Narrow EngineService subset for Wave 2 trust, quick-text, output-preview and batch-group APIs. */
export type Wave2EngineSlice = Pick<EngineService, "securityInfo" | "batchGroups" | "decideBatchGroup" | "redactText" | "outputPreview">;

const QUICK_RULES: { category: string; placeholder: string; re: RegExp }[] = [
  { category: "id_number", placeholder: "[证件号]", re: /\b[1-9]\d{5}(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[\dXx]\b/g },
  { category: "phone", placeholder: "[手机号]", re: /(?<!\d)1[3-9]\d{9}(?!\d)/g },
  { category: "email", placeholder: "[邮箱]", re: /\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b/g },
  { category: "payment_card", placeholder: "[银行卡]", re: /(?<!\d)(?:62\d{14,17}|4\d{15}|5[1-5]\d{14})(?!\d)/g },
  { category: "ip_address", placeholder: "[IP地址]", re: /\b(?:(?:25[0-5]|2[0-4]\d|1?\d?\d)\.){3}(?:25[0-5]|2[0-4]\d|1?\d?\d)\b/g },
];

/** Realistic local-only in-memory redaction mock for browser dev and unit tests. */
export function mockRedactText(text: string, preset = ""): EngineQuickTextResult {
  const presetName = preset || "办公外发（示例）";
  if (!text) return { redactedText: "", findings: [], presetName };

  type Match = { start: number; end: number; category: string; text: string; replacement: string };
  const raw: Match[] = [];
  for (const rule of QUICK_RULES) {
    const re = new RegExp(rule.re.source, rule.re.flags);
    let m: RegExpExecArray | null;
    while ((m = re.exec(text)) !== null) {
      if (m[0].length === 0) break;
      raw.push({
        start: m.index,
        end: m.index + m[0].length,
        category: rule.category,
        text: m[0],
        replacement: rule.placeholder,
      });
    }
  }
  raw.sort((a, b) => (a.start !== b.start ? a.start - b.start : b.end - a.end));
  const merged: Match[] = [];
  let end = 0;
  for (const item of raw) {
    if (item.start < end) continue;
    merged.push(item);
    end = item.end;
  }

  let cursor = 0;
  let out = "";
  const findings: EngineQuickTextHit[] = [];
  for (const item of merged) {
    out += text.slice(cursor, item.start) + item.replacement;
    cursor = item.end;
    findings.push({
      start: item.start,
      end: item.end,
      category: item.category,
      text: item.text,
      replacement: item.replacement,
      action: "placeholder",
    });
  }
  out += text.slice(cursor);
  return { redactedText: out, findings, presetName };
}

/** Realistic mock security posture for browser dev and unit tests. */
export function mockSecurityInfo(overrides: Partial<EngineSecurityInfo> = {}): EngineSecurityInfo {
  return {
    outboundCount: 0,
    recentConnections: [],
    workspaceEncrypted: true,
    keychainProtected: true,
    sandboxSupported: true,
    sandboxStatus: "darwin-seatbelt: enforced (deny-default fs, write-allowlist, network-deny, no-fork)",
    offlineMode: true,
    ...overrides,
  };
}

/** Stateful browser/test mock for Wave 2 EngineService APIs. */
export function createMockWave2Engine(seed: {
  security?: Partial<EngineSecurityInfo>;
  groups?: Record<string, EngineBatchValueGroup[]>;
  previews?: Record<string, EngineOutputPreview>;
} = {}): Wave2EngineSlice {
  const groupsByBatch = new Map<string, EngineBatchValueGroup[]>();
  for (const [b, list] of Object.entries(seed.groups ?? {})) {
    groupsByBatch.set(b, list.map((g) => ({ ...g, jobIds: g.jobIds ? [...g.jobIds] : [] })));
  }
  const previewsByJob = new Map<string, EngineOutputPreview>(Object.entries(seed.previews ?? {}));

  return {
    async securityInfo() {
      return mockSecurityInfo(seed.security);
    },
    async batchGroups(batch: string) {
      return (groupsByBatch.get(batch) ?? []).map((g) => ({ ...g, jobIds: g.jobIds ? [...g.jobIds] : [] }));
    },
    async decideBatchGroup(batch: string, groupKey: string, keep: boolean): Promise<EngineBatchGroupDecisionResult> {
      const list = groupsByBatch.get(batch) ?? [];
      const found = list.find((g) => g.key === groupKey);
      if (!found) return { applied: 0, appliedFindings: 0, skipped: 0 };
      found.decision = keep ? "keep" : "redact";
      found.pending = 0;
      return { applied: found.files, appliedFindings: found.count, skipped: 0 };
    },
    async redactText(text: string, preset?: string) {
      return mockRedactText(text, preset);
    },
    async outputPreview(job: string): Promise<EngineOutputPreview> {
      const hit = previewsByJob.get(job);
      if (hit) return { ...hit };
      return {
        job,
        outputName: `${job}.txt`,
        format: "txt",
        text: "联系人：[姓名]\n电话：[手机号]\n邮箱：[邮箱]\n",
        truncated: false,
        bytes: 49,
        digest: "sha256:mock",
        previewable: true,
      };
    },
  };
}
