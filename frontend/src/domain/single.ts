// Pure operations on the document of a single-file task: creating it, hit and image decisions, and derived values.
import { buildDocument } from "./sampleDocument";
import { outputName, sizeStr } from "./format";
import type {
  BatchSummary, CategoryId, DocImage, Hit, Single, Treatment, ViewMode,
} from "./types";

export interface NewSingleDefaults {
  mode: ViewMode;
  preset: string;
  modelId: string | null;
}

export function createSingle(name: string, ext: string, size: number | undefined, defaults: NewSingleDefaults, extra: Partial<Single> = {}): Single {
  return {
    name, ext, size: sizeStr(size || 1887436), phase: "processing", stage: 0, sp: 0, mode: defaults.mode, focus: -1, catAct: {},
    preset: defaults.preset, modelId: defaults.modelId, out: "桌面 / 已脱敏", sameAll: true, from: null, page: 0, runId: 0,
    ...buildDocument(),
    ...extra,
  };
}

export const treatmentOf = (s: Pick<Single, "catAct">, t: CategoryId): Treatment => s.catAct[t] || "mask";

/** Ids of the hits in reading order. */
export function orderedHitIds(s: Pick<Single, "pages">): number[] {
  const ids: number[] = [];
  s.pages.forEach((pg) => pg.forEach((b) => (b.segs || []).forEach((g) => { if (g.h != null) ids.push(g.h); })));
  return ids;
}

export interface CategoryStat {
  redacted: number;
  kept: number;
  /** Low-confidence hits not looked at yet. */
  unseen: number;
}
export function categoryStats(s: Pick<Single, "hits">): Record<CategoryId, CategoryStat> {
  const m: Record<CategoryId, CategoryStat> = {};
  s.hits.forEach((h) => {
    const o = (m[h.type] ||= { redacted: 0, kept: 0, unseen: 0 });
    if (h.state === "redact") o.redacted++;
    else o.kept++;
    if (h.low && !h.seen) o.unseen++;
  });
  return m;
}

export const unseenLowHits = (s: Pick<Single, "hits">): Hit[] => s.hits.filter((h) => h.low && !h.seen);
export const redactedCount = (s: Pick<Single, "hits">): number => s.hits.filter((h) => h.state === "redact").length;
export const keptImageCount = (s: Pick<Single, "imgs">): number => s.imgs.filter((i) => i.act === "keep").length;
/** Keeping an image means the output is a partial result. */
export const isPartialResult = (s: Pick<Single, "imgs">): boolean => keptImageCount(s) > 0;

export function imageSummary(s: Pick<Single, "imgs">, verb: string): string {
  const n = s.imgs.length;
  const k = keptImageCount(s);
  return !k ? verb : k === n ? "保留" : "保留 " + k + " · " + verb + " " + (n - k);
}

/** Hits with the same text and category as `h` (the “同值一起” group). */
export const sameValueHits = (s: Pick<Single, "hits">, h: Hit): Hit[] => s.hits.filter((x) => x.text === h.text && x.type === h.type);

/** Normalize term text for grouping repeated values in the review sidebar. */
export const normalizeTermText = (text: string): string => text.trim().replace(/\s+/g, " ");

export interface TermGroup {
  key: string;
  type: CategoryId;
  text: string;
  /** Hit ids in document reading order. */
  hitIds: number[];
  redacted: number;
  kept: number;
  unseen: number;
}

/** Group hits by normalized `(type, text)`, sorted by occurrence count desc then first appearance. */
export function termGroups(s: Pick<Single, "hits" | "pages">): TermGroup[] {
  const ordered = orderedHitIds(s);
  const seenIds = new Set(ordered);
  // Include hits that might not sit in text segments (e.g. raster PDF pages).
  for (const h of s.hits) {
    if (!seenIds.has(h.id)) ordered.push(h.id);
  }
  const map = new Map<string, TermGroup>();
  const list: TermGroup[] = [];
  for (const id of ordered) {
    const h = s.hits[id];
    if (!h) continue;
    const norm = normalizeTermText(h.text);
    const key = h.type + "\0" + norm;
    let g = map.get(key);
    if (!g) {
      g = { key, type: h.type, text: norm || h.text, hitIds: [], redacted: 0, kept: 0, unseen: 0 };
      map.set(key, g);
      list.push(g);
    }
    g.hitIds.push(h.id);
    if (h.state === "redact") g.redacted++;
    else g.kept++;
    if (h.low && !h.seen) g.unseen++;
  }
  return list.sort((a, b) => b.hitIds.length - a.hitIds.length);
}

export interface ManualSelection {
  /** `page.block.segment` of the text run the selection lies in. */
  k: string;
  st: number;
  en: number;
  text: string;
  /** Exact occurrences of `text` in plain-text runs across the document (computed when selecting). */
  count?: number;
}

/**
 * Find all non-overlapping exact occurrences of `sel.text` across plain-text segments of the document.
 * Always includes `sel` itself at its exact coordinates so overlapping strings (e.g. "aa" in "aaa") stay anchored.
 */
export function findManualOccurrences(s: Pick<Single, "pages">, sel: ManualSelection): ManualSelection[] {
  const needle = sel.text;
  if (!needle) return [];
  const out: ManualSelection[] = [];
  const scanRange = (k: string, text: string, from: number, to: number) => {
    let pos = from;
    while (pos <= to - needle.length) {
      const idx = text.indexOf(needle, pos);
      if (idx < 0 || idx + needle.length > to) break;
      out.push({ k, st: idx, en: idx + needle.length, text: needle });
      pos = idx + needle.length;
    }
  };
  s.pages.forEach((page, pi) => {
    page.forEach((block, bi) => {
      (block.segs || []).forEach((seg, si) => {
        if (seg.h != null) return;
        const k = `${pi}.${bi}.${si}`;
        if (k === sel.k && seg.t.slice(sel.st, sel.en) === needle) {
          scanRange(k, seg.t, 0, sel.st);
          out.push({ k, st: sel.st, en: sel.en, text: needle });
          scanRange(k, seg.t, sel.en, seg.t.length);
        } else {
          scanRange(k, seg.t, 0, seg.t.length);
        }
      });
    });
  });
  return out;
}

/** Turns a selected piece of plain text into a manual hit and splits the text run around it. */
export function addManualHit(s: Single, sel: ManualSelection, type: CategoryId): void {
  const [pi, bi, si] = sel.k.split(".").map(Number) as [number, number, number];
  const b = s.pages[pi]![bi]!;
  const g = b.segs![si] as { t: string };
  const h: Hit = {
    id: s.hits.length, type, text: sel.text, low: false, seen: true, src: "人工添加", state: "redact",
    page: pi, para: b.at.para, sec: b.at.sec, manual: true,
  };
  s.hits.push(h);
  const parts: Single["pages"][number][number]["segs"] = [];
  if (sel.st > 0) parts!.push({ t: g.t.slice(0, sel.st) });
  parts!.push({ h: h.id });
  if (sel.en < g.t.length) parts!.push({ t: g.t.slice(sel.en) });
  b.segs!.splice(si, 1, ...parts!);
}

/** Applies multiple non-overlapping manual selections safely from back to front so offsets never shift. */
export function addManualHits(s: Single, selections: ManualSelection[], type: CategoryId): number {
  const ordered = [...selections].sort((a, b) => {
    const [ap, ab, as] = a.k.split(".").map(Number) as [number, number, number];
    const [bp, bb, bs] = b.k.split(".").map(Number) as [number, number, number];
    return bp - ap || bb - ab || bs - as || b.st - a.st;
  });
  let added = 0;
  for (const sel of ordered) {
    const [pi, bi, si] = sel.k.split(".").map(Number) as [number, number, number];
    const b = s.pages[pi]?.[bi];
    const g = b?.segs?.[si];
    if (!b || !g || g.h != null) continue;
    if (g.t.slice(sel.st, sel.en) !== sel.text) continue;
    addManualHit(s, sel, type);
    added++;
  }
  return added;
}

export type DocSearchMatch =
  | { index: number; kind: "hit"; page: number; hitId: number }
  | { index: number; kind: "text"; page: number; k: string; start: number; end: number };

/** Case-insensitive in-document search across both plain-text runs and detected hits in reading order. */
export function findDocumentMatches(s: Pick<Single, "pages" | "hits">, rawQuery: string): DocSearchMatch[] {
  const q = rawQuery.trim().toLowerCase();
  if (!q) return [];
  const matches: DocSearchMatch[] = [];
  const seenHits = new Set<number>();
  s.pages.forEach((page, pi) => {
    page.forEach((block, bi) => {
      (block.segs || []).forEach((seg, si) => {
        if (seg.h != null) {
          seenHits.add(seg.h);
          const h = s.hits[seg.h];
          if (h && h.text.toLowerCase().includes(q)) {
            matches.push({ index: matches.length, kind: "hit", page: pi, hitId: h.id });
          }
          return;
        }
        const lower = seg.t.toLowerCase();
        const k = `${pi}.${bi}.${si}`;
        let pos = 0;
        while (pos <= lower.length - q.length) {
          const idx = lower.indexOf(q, pos);
          if (idx < 0) break;
          matches.push({ index: matches.length, kind: "text", page: pi, k, start: idx, end: idx + q.length });
          pos = idx + q.length;
        }
      });
    });
  });
  // Also match hits that do not sit in text segments (e.g. raster PDF pages).
  for (const h of s.hits) {
    if (!seenHits.has(h.id) && h.text.toLowerCase().includes(q)) {
      matches.push({ index: matches.length, kind: "hit", page: h.page, hitId: h.id });
    }
  }
  return matches;
}

/** The manifest of a single file: one row, shaped like a batch so the same page can show it. */
export function singleManifest(s: Single): BatchSummary {
  const partial = isPartialResult(s);
  const man = s.hits.some((h) => h.manual || h.state === "keep") || partial || Object.keys(s.catAct || {}).length > 0;
  return {
    title: s.name, n: 1, out: s.out, phase: "result", manifestFilter: s.manifestFilter, manifestLimit: s.manifestLimit,
    files: [{
      i: 0, id: "T0001", ext: s.ext, outputName: s.live ? s.live.output : outputName(s.name, s.ext), st: partial ? "partial" : "done", man,
      ...(s.live ? { sha: s.live.digest ?? "" } : {}),
    }],
  };
}

export function setImageActions(imgs: DocImage[], act: DocImage["act"]): void {
  imgs.forEach((i) => { i.act = act; });
}

