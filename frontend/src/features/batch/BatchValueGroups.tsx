import { useCallback, useEffect, useMemo, useState } from "react";
import { errorText } from "../../actions/live";
import { categoryName } from "../../domain/categories";
import { fmt } from "../../domain/format";
import type { Batch } from "../../domain/types";
import { toast } from "../../overlay/store";
import { useAppState } from "../../store";
import { Button, Empty, Icon, Pill, Swatch } from "../../ui";
import {
  extEngine,
  normalizeBatchGroup,
  type EngineBatchValueGroup,
  type EngineDecideBatchGroupResult,
} from "../shared/extEngine";

interface BatchValueGroupsProps {
  batch: Batch;
  /** Compact mode for embedding inside ReviewPanel. */
  compact?: boolean;
  /** Maximum groups shown before expanding (defaults to 6, or 3 when compact). */
  maxInitial?: number;
}

type LoadMode = "live" | "unavailable" | "demo";

/** Local in-memory decision overrides for demo mode so TodoTab & ReviewPage stay in sync. */
const demoOverrides = new Map<string, "redact" | "keep">();

export function resetDemoBatchGroups(): void {
  demoOverrides.clear();
}

function buildDemoGroups(batch: Batch): EngineBatchValueGroup[] {
  const activeFiles = batch.files.filter((f) => f.st !== "bad" && f.st !== "skipped").length;
  if (activeFiles < 1) return [];
  const cap = (n: number) => Math.max(1, Math.min(n, activeFiles));
  const seed: Omit<EngineBatchValueGroup, "decision">[] = [
    { key: "demo:org:xinghe", category: "organization", sample: "星河科技有限公司", count: Math.max(2, Math.min(46, activeFiles * 2)), files: cap(18), pending: cap(6), jobIds: [] },
    { key: "demo:phone:138", category: "phone", sample: "13812345678", count: Math.max(2, Math.min(24, activeFiles)), files: cap(12), pending: cap(4), jobIds: [] },
    { key: "demo:email:zhanglei", category: "email", sample: "zhanglei@xinghe.cn", count: Math.max(2, Math.min(16, activeFiles)), files: cap(9), pending: cap(3), jobIds: [] },
    { key: "demo:id:110105", category: "id_number", sample: "110105199003074519", count: Math.max(1, Math.min(11, activeFiles)), files: cap(7), pending: cap(2), jobIds: [] },
  ];
  const scope = batch.title || "batch";
  return seed.map((g) => {
    const ov = demoOverrides.get(`${scope}:${g.key}`);
    return {
      ...g,
      pending: ov ? 0 : g.pending,
      decision: ov ?? "mixed",
    };
  });
}

function decisionMeta(decision: string): { label: string; tone: "ok" | "warn" | "ghost" } {
  if (decision === "redact") return { label: "全批次涂抹", tone: "ok" };
  if (decision === "keep") return { label: "全批次保留", tone: "warn" };
  return { label: "待统一", tone: "ghost" };
}

/**
 * Same-value grouped review across a batch: inspect repeated sensitive values (e.g. "星河科技有限公司 · 46 处 · 18 份")
 * and apply batch-wide redact/keep decisions in one click via `extEngine()?.decideBatchGroup` (or local demo fallback).
 */
export function BatchValueGroups({ batch, compact = false, maxInitial }: BatchValueGroupsProps) {
  const categories = useAppState((s) => s.categories);
  const isLiveBatch = !!batch.live;
  const liveBatchId = batch.live?.id || "";
  const [groups, setGroups] = useState<EngineBatchValueGroup[]>([]);
  const [mode, setMode] = useState<LoadMode>(isLiveBatch ? "unavailable" : "demo");
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [busyKey, setBusyKey] = useState<string | null>(null);
  const [expanded, setExpanded] = useState(false);
  const [demoTick, setDemoTick] = useState(0);

  const demoList = useMemo(() => (isLiveBatch ? [] : buildDemoGroups(batch)), [batch, isLiveBatch, demoTick]);

  const loadLive = useCallback(async () => {
    if (!isLiveBatch) {
      setMode("demo");
      setLoading(false);
      setLoadError(null);
      return;
    }
    const ext = extEngine();
    if (!liveBatchId || !ext?.batchGroups) {
      setMode("unavailable");
      setGroups([]);
      setLoading(false);
      setLoadError(null);
      return;
    }
    setMode("live");
    setLoading(true);
    setLoadError(null);
    try {
      const raw = await ext.batchGroups(liveBatchId);
      const list = Array.isArray(raw) ? raw.map(normalizeBatchGroup) : [];
      setGroups(list);
    } catch (err) {
      setLoadError(errorText(err));
    } finally {
      setLoading(false);
    }
  }, [isLiveBatch, liveBatchId]);

  useEffect(() => {
    void loadLive();
  }, [loadLive]);

  const items = mode === "live" ? groups : mode === "demo" ? demoList : [];
  const limit = maxInitial ?? (compact ? 3 : 6);
  const visible = expanded ? items : items.slice(0, limit);
  const remaining = items.length - visible.length;

  const apply = async (group: EngineBatchValueGroup, keep: boolean) => {
    if (busyKey) return;
    const ext = extEngine();
    const actionLabel = keep ? "全批次保留" : "全批次涂抹";

    if (isLiveBatch) {
      if (!liveBatchId || !ext?.decideBatchGroup) return;
      setBusyKey(group.key);
      try {
        const res = (await ext.decideBatchGroup(liveBatchId, group.key, keep)) as EngineDecideBatchGroupResult | void;
        // Confirm from kernel before claiming success on screen.
        if (ext.batchGroups) {
          try {
            const refreshed = await ext.batchGroups(liveBatchId);
            setGroups(Array.isArray(refreshed) ? refreshed.map(normalizeBatchGroup) : []);
          } catch {
            setGroups((prev) =>
              prev.map((g) => (g.key === group.key ? { ...g, decision: keep ? "keep" : "redact", pending: 0 } : g)),
            );
          }
        } else {
          setGroups((prev) =>
            prev.map((g) => (g.key === group.key ? { ...g, decision: keep ? "keep" : "redact", pending: 0 } : g)),
          );
        }
        const skipped = typeof res?.skipped === "number" ? res.skipped : 0;
        const applied = typeof res?.applied === "number" ? res.applied : group.files;
        if (skipped > 0) {
          toast(`已对「${group.sample}」执行${actionLabel}（${fmt(applied)} 份生效，${fmt(skipped)} 份已进入导出未更改）`);
        } else {
          toast(`已对「${group.sample}」执行${actionLabel}`);
        }
      } catch (err) {
        toast(errorText(err));
      } finally {
        setBusyKey(null);
      }
      return;
    }

    const scope = batch.title || "batch";
    demoOverrides.set(`${scope}:${group.key}`, keep ? "keep" : "redact");
    setDemoTick((n) => n + 1);
    toast(`已对「${group.sample}」执行${actionLabel}`);
  };

  if (mode === "unavailable") {
    return (
      <section
        className={compact ? "bvg-section compact" : "bvg-section"}
        aria-label="按相同敏感词批量处理"
        data-bvg-mode="unavailable"
      >
        <div className="bvg-head">
          <div className="bvg-head-title">
            <Icon name="layers" size={14} />
            <span>按相同敏感词批量处理</span>
          </div>
        </div>
        <div className="bvg-state muted sm">当前引擎暂未提供跨文件相同敏感词汇总，请在文件列表中逐份复核。</div>
      </section>
    );
  }

  return (
    <section
      className={compact ? "bvg-section compact" : "bvg-section"}
      aria-label="按相同敏感词批量处理"
      data-bvg-mode={mode}
    >
      <div className="bvg-head">
        <div className="bvg-head-title">
          <Icon name="layers" size={14} />
          <span>按相同敏感词批量处理</span>
          {items.length > 0 && <span className="bvg-count num">{items.length}</span>}
        </div>
        {mode === "live" && (
          <button
            type="button"
            className="bvg-refresh"
            disabled={loading}
            onClick={() => void loadLive()}
            aria-label="刷新相同敏感词分组"
          >
            <Icon name="retry" size={13} />
            <span>{loading ? "加载中…" : "刷新"}</span>
          </button>
        )}
      </div>

      {loading && items.length === 0 && (
        <div className="bvg-state muted sm">正在汇总全批次重复敏感词…</div>
      )}

      {loadError && (
        <div className="bvg-state bvg-err" role="alert">
          <span>{loadError}</span>
          <Button className="bvg-btn" onClick={() => void loadLive()}>重试</Button>
        </div>
      )}

      {!loading && !loadError && items.length === 0 && (
        <Empty padding={compact ? "14px 8px" : "20px 12px"}>暂无跨文件重复出现的敏感词</Empty>
      )}

      {items.length > 0 && (
        <div className="bvg-list">
          {visible.map((g) => {
            const busy = busyKey === g.key;
            const meta = decisionMeta(g.decision);
            const catLabel = categoryName(categories, g.category);
            return (
              <div className="bvg-row" key={g.key} data-bvg-key={g.key}>
                <div className="bvg-info">
                  <div className="bvg-top">
                    <Swatch category={g.category} />
                    <span className="bvg-sample" title={g.sample}>
                      {g.sample || catLabel}
                    </span>
                    <Pill tone={meta.tone}>{meta.label}</Pill>
                  </div>
                  <div className="bvg-meta num">
                    <span>{catLabel}</span>
                    <span>·</span>
                    <span>{fmt(g.count)} 处</span>
                    <span>·</span>
                    <span>{fmt(g.files)} 份</span>
                    {g.pending > 0 && (
                      <>
                        <span>·</span>
                        <span className="bvg-pending">{fmt(g.pending)} 处待定</span>
                      </>
                    )}
                  </div>
                </div>
                <div className="bvg-acts">
                  <Button
                    className="bvg-btn"
                    variant={g.decision === "redact" ? "primary" : "secondary"}
                    disabled={busy}
                    aria-pressed={g.decision === "redact"}
                    aria-label={`${g.sample} 全批次涂抹`}
                    onClick={() => void apply(g, false)}
                  >
                    全批次涂抹
                  </Button>
                  <Button
                    className="bvg-btn"
                    variant={g.decision === "keep" ? "primary" : "secondary"}
                    disabled={busy}
                    aria-pressed={g.decision === "keep"}
                    aria-label={`${g.sample} 全批次保留`}
                    onClick={() => void apply(g, true)}
                  >
                    全批次保留
                  </Button>
                </div>
              </div>
            );
          })}
        </div>
      )}

      {remaining > 0 && (
        <button type="button" className="bvg-more" onClick={() => setExpanded(true)}>
          展开其余 {remaining} 个敏感词分组
        </button>
      )}
    </section>
  );
}
