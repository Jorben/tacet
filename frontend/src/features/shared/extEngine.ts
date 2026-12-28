// Canonical helpers and narrow runtime normalizers for Wave 2 engine APIs.
// All data types come directly from `services/types.ts` (matching internal/app/core.go + Wails bindings)
// so desktop live mode cannot silently drift on field names or types.
import { liveEngine } from "../../actions/live";
import { categoryPlaceholder, type CategoryInfo } from "../../domain/categories";
import { treatmentOf } from "../../domain/single";
import type { Single } from "../../domain/types";
import type {
  EngineBatchGroupDecisionResult,
  EngineBatchValueGroup,
  EngineNetEvent,
  EngineOutputPreview,
  EngineQuickTextHit,
  EngineQuickTextResult,
  EngineSecurityInfo,
  EngineService,
} from "../../services/types";

export type {
  EngineBatchGroupDecisionResult,
  EngineBatchValueGroup,
  EngineNetEvent,
  EngineOutputPreview,
  EngineQuickTextHit,
  EngineQuickTextResult,
  EngineSecurityInfo,
};

export type NetEvent = EngineNetEvent;
export type EngineDecideBatchGroupResult = EngineBatchGroupDecisionResult;

export type ExtendedEngineService = Pick<
  EngineService,
  "securityInfo" | "batchGroups" | "decideBatchGroup" | "redactText" | "outputPreview"
>;

export type ExtEngine = Omit<EngineService, keyof ExtendedEngineService> & Partial<ExtendedEngineService>;

export function extEngine(): ExtEngine | undefined {
  return liveEngine();
}

type AnyRecord = Record<string, unknown>;

function pickStr(o: AnyRecord, ...keys: string[]): string {
  for (const k of keys) {
    if (typeof o[k] === "string") return o[k] as string;
  }
  return "";
}

function pickNum(o: AnyRecord, fallback: number, ...keys: string[]): number {
  for (const k of keys) {
    if (typeof o[k] === "number" && Number.isFinite(o[k])) return o[k] as number;
  }
  return fallback;
}

function pickBool(o: AnyRecord, fallback: boolean, ...keys: string[]): boolean {
  for (const k of keys) {
    if (typeof o[k] === "boolean") return o[k] as boolean;
  }
  return fallback;
}

export function normalizeSecurityInfo(raw: unknown): EngineSecurityInfo {
  const o = (raw && typeof raw === "object" ? raw : {}) as AnyRecord;
  const connsRaw = (o.recentConnections ?? o.recent_connections ?? o.RecentConnections) as unknown;
  const recentConnections: EngineNetEvent[] = Array.isArray(connsRaw)
    ? connsRaw
        .filter((x): x is AnyRecord => !!x && typeof x === "object")
        .map((x) => ({
          host: pickStr(x, "host", "Host"),
          purpose: pickStr(x, "purpose", "Purpose"),
          timestamp: pickNum(x, 0, "timestamp", "Timestamp"),
          status: pickStr(x, "status", "Status"),
        }))
    : [];
  return {
    outboundCount: pickNum(o, 0, "outboundCount", "outbound_count", "OutboundCount"),
    recentConnections,
    workspaceEncrypted: pickBool(o, true, "workspaceEncrypted", "workspace_encrypted", "WorkspaceEncrypted"),
    keychainProtected: pickBool(o, true, "keychainProtected", "keychain_protected", "KeychainProtected"),
    sandboxSupported: pickBool(o, false, "sandboxSupported", "sandbox_supported", "SandboxSupported"),
    sandboxStatus: pickStr(o, "sandboxStatus", "sandbox_status", "SandboxStatus"),
    offlineMode: pickBool(o, true, "offlineMode", "offline_mode", "OfflineMode"),
  };
}

function normalizeGroupDecision(v: string): EngineBatchValueGroup["decision"] {
  if (v === "keep" || v === "mixed" || v === "redact") return v;
  return "redact";
}

export function normalizeBatchGroup(raw: unknown): EngineBatchValueGroup {
  const o = (raw && typeof raw === "object" ? raw : {}) as AnyRecord;
  const idsRaw = (o.jobIds ?? o.job_ids ?? o.JobIDs) as unknown;
  return {
    key: pickStr(o, "key", "Key"),
    category: pickStr(o, "category", "Category") || "other",
    sample: pickStr(o, "sample", "Sample"),
    count: pickNum(o, 0, "count", "Count"),
    files: pickNum(o, 0, "files", "Files"),
    pending: pickNum(o, 0, "pending", "Pending"),
    decision: normalizeGroupDecision(pickStr(o, "decision", "Decision")),
    jobIds: Array.isArray(idsRaw) ? idsRaw.map(String) : [],
  };
}

export function normalizeQuickTextResult(raw: unknown): EngineQuickTextResult {
  const o = (raw && typeof raw === "object" ? raw : {}) as AnyRecord;
  const findingsRaw = (o.findings ?? o.Findings) as unknown;
  const findings: EngineQuickTextHit[] = Array.isArray(findingsRaw)
    ? findingsRaw
        .filter((x): x is AnyRecord => !!x && typeof x === "object")
        .map((x) => ({
          start: pickNum(x, 0, "start", "Start"),
          end: pickNum(x, 0, "end", "End"),
          category: pickStr(x, "category", "Category") || "other",
          text: pickStr(x, "text", "Text"),
          replacement: pickStr(x, "replacement", "Replacement"),
          action: pickStr(x, "action", "Action"),
        }))
    : [];
  return {
    redactedText: pickStr(o, "redactedText", "redacted_text", "RedactedText"),
    findings,
    presetName: pickStr(o, "presetName", "preset_name", "PresetName"),
  };
}

export function normalizeOutputPreview(raw: unknown): EngineOutputPreview {
  const o = (raw && typeof raw === "object" ? raw : {}) as AnyRecord;
  const text = pickStr(o, "text", "Text", "content", "Content");
  return {
    job: pickStr(o, "job", "Job"),
    outputName: pickStr(o, "outputName", "output_name", "OutputName"),
    format: pickStr(o, "format", "Format"),
    text,
    truncated: pickBool(o, false, "truncated", "Truncated"),
    bytes: pickNum(o, 0, "bytes", "Bytes"),
    digest: pickStr(o, "digest", "Digest"),
    previewable: pickBool(o, Boolean(text), "previewable", "Previewable"),
  };
}

const TEXT_FORMATS = new Set(["txt", "md", "log", "csv", "json", "jsonl"]);

export function isTextFormat(ext: string | undefined): boolean {
  if (!ext) return false;
  return TEXT_FORMATS.has(ext.replace(/^\./, "").trim().toLowerCase());
}

export function maskFallback(value: string): string {
  const n = Math.min(Math.max(value.length, 3), 8);
  return "█".repeat(n);
}

/** Reconstructs the redacted plain text of a Single document (used in demo mode or as fallback). */
export function renderDemoRedactedText(single: Single, categories: readonly CategoryInfo[]): string {
  const hitById = new Map(single.hits.map((h) => [h.id, h] as const));
  const pages = single.pages
    .map((blocks) =>
      blocks
        .map((b) => {
          if (!b.segs?.length) return "";
          return b.segs
            .map((seg) => {
              if (seg.h == null) return seg.t ?? "";
              const h = hitById.get(seg.h) ?? single.hits[seg.h];
              if (!h) return "";
              if (h.state === "keep") return h.text;
              return treatmentOf(single, h.type) === "ph" ? categoryPlaceholder(categories, h.type) : maskFallback(h.text);
            })
            .join("");
        })
        .filter(Boolean)
        .join("\n"),
    )
    .filter(Boolean);
  return pages.join("\n\n");
}

/** Copies text to the system clipboard with a safe DOM fallback for browsers/WebViews without async clipboard API. */
export async function copyToClipboard(text: string): Promise<boolean> {
  if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // fall through to execCommand fallback
    }
  }
  if (typeof document === "undefined") return false;
  try {
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    ta.style.pointerEvents = "none";
    document.body.appendChild(ta);
    ta.select();
    const ok = typeof document.execCommand === "function" ? document.execCommand("copy") : true;
    ta.remove();
    return ok !== false;
  } catch {
    return false;
  }
}

/** Host element for self-contained dialogs/popovers inside the app window (below #layer toast). */
export function portalHost(): Element {
  return (typeof document !== "undefined" && document.querySelector("#win")) || document.body;
}
