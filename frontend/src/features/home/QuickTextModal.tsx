import { useEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { presetEngineId } from "../../actions/liveConfig";
import { categoryName, categoryPlaceholder, type CategoryInfo } from "../../domain/categories";
import { presetTreatment } from "../../domain/presets";
import { simulateTest } from "../../domain/presetTest";
import type { CategoryId, ModelPlugin, Preset, Ruleset } from "../../domain/types";
import { toast } from "../../overlay/store";
import { useAppState } from "../../store";
import { Button, Icon, Pill, Swatch, categoryColor } from "../../ui";
import {
  copyToClipboard,
  extEngine,
  maskFallback,
  normalizeQuickTextResult,
  portalHost,
  type EngineQuickTextResult,
} from "../shared/extEngine";

export interface QuickTextModalProps {
  open: boolean;
  initialText: string;
  initialPreset: string;
  onClose: () => void;
}

interface QuickHit {
  key: string;
  start: number;
  end: number;
  category: CategoryId;
  label: string;
  text: string;
  replacement: string;
}

const SAMPLE_QUICK_TEXT = [
  "联系人：王晓明，手机 13812345678，邮箱 wangxm@xinghe.cn。",
  "身份证 11010519491231002X，收款银行卡 6222020200112233446，服务器 IP 10.12.0.8。",
].join("\n");

const MAX_QUICK_TEXT = 256 * 1024;

function luhnOk(s: string): boolean {
  let sum = 0;
  for (let i = 0; i < s.length; i++) {
    let d = +s[s.length - 1 - i]!;
    if (i % 2) {
      d *= 2;
      if (d > 9) d -= 9;
    }
    sum += d;
  }
  return sum % 10 === 0;
}

const FALLBACK_PATTERNS: { category: CategoryId; re: RegExp; group?: number; ok?: (s: string) => boolean }[] = [
  { category: "phone", re: /(?<![0-9])1[3-9]\d{9}(?![0-9])/gu },
  { category: "email", re: /[\w.+-]+@[\w-]+(?:\.[\w-]+)+/gu },
  { category: "id_number", re: /(?<![0-9])\d{17}[\dXx](?![0-9A-Za-z])/gu },
  { category: "payment_card", re: /(?<![0-9])\d{16,19}(?![0-9Xx])/gu, ok: luhnOk },
  {
    category: "ip_address",
    re: /(?<![0-9.])(?:(?:25[0-5]|2[0-4]\d|1?\d?\d)\.){3}(?:25[0-5]|2[0-4]\d|1?\d?\d)(?![0-9.])/gu,
  },
  { category: "person", re: /(?:姓名|联系人|负责人|经办人|申请人)[:：]\s*([\u4e00-\u9fa5]{2,4})/gu, group: 1 },
];

function replacementFor(preset: Preset | undefined, cat: CategoryId, value: string, categories: readonly CategoryInfo[]): string {
  const mode = preset ? presetTreatment(preset, cat) : "mask";
  return mode === "ph" ? categoryPlaceholder(categories, cat) : maskFallback(value);
}

/** Deduplicates overlapping hits, preferring earliest start and longest span. */
function dedupeHits(raw: QuickHit[]): QuickHit[] {
  const sorted = [...raw].sort((a, b) => a.start - b.start || b.end - a.end || a.category.localeCompare(b.category));
  const out: QuickHit[] = [];
  let cursor = 0;
  for (const h of sorted) {
    if (h.end <= h.start) continue;
    if (h.start < cursor) continue;
    out.push(h);
    cursor = h.end;
  }
  return out;
}

function detectLocally(
  text: string,
  preset: Preset | undefined,
  rulesets: Ruleset[],
  models: ModelPlugin[],
  categories: readonly CategoryInfo[],
): QuickHit[] {
  if (!text.trim()) return [];
  const raw: QuickHit[] = [];

  if (preset) {
    const sim = simulateTest(preset, rulesets, models, text, categories);
    for (const h of sim.hits) {
      if (h.model?.below && !h.rules.length) continue;
      const val = text.slice(h.start, h.end);
      raw.push({
        key: `${h.start}:${h.end}:${h.cat}`,
        start: h.start,
        end: h.end,
        category: h.cat,
        label: h.label,
        text: val,
        replacement: replacementFor(preset, h.cat, val, categories),
      });
    }
  }

  for (const pat of FALLBACK_PATTERNS) {
    if (preset && presetTreatment(preset, pat.category) === "off") continue;
    for (const m of text.matchAll(pat.re)) {
      if (!m[0] || m.index == null) continue;
      let start = m.index;
      let val = m[0];
      if (pat.group != null && m[pat.group] != null) {
        start += m[0].indexOf(m[pat.group]!);
        val = m[pat.group]!;
      }
      if (pat.ok && !pat.ok(val)) continue;
      const end = start + val.length;
      raw.push({
        key: `${start}:${end}:${pat.category}`,
        start,
        end,
        category: pat.category,
        label: categoryName(categories, pat.category),
        text: val,
        replacement: replacementFor(preset, pat.category, val, categories),
      });
    }
  }

  return dedupeHits(raw);
}

function buildRedactedText(text: string, hits: QuickHit[], keptKeys: ReadonlySet<string>): string {
  if (!hits.length) return text;
  let out = "";
  let at = 0;
  for (const h of hits) {
    if (h.start < at) continue;
    out += text.slice(at, h.start);
    out += keptKeys.has(h.key) ? text.slice(h.start, h.end) : h.replacement;
    at = h.end;
  }
  if (at < text.length) out += text.slice(at);
  return out;
}

/** Self-contained ⌘V clipboard quick text redaction modal. Never writes files to disk. */
export function QuickTextModal({ open, initialText, initialPreset, onClose }: QuickTextModalProps) {
  const presets = useAppState((s) => s.presets);
  const rulesets = useAppState((s) => s.rulesets);
  const models = useAppState((s) => s.models);
  const categories = useAppState((s) => s.categories);

  const [text, setText] = useState(initialText);
  const [presetName, setPresetName] = useState(initialPreset);
  const [keptKeys, setKeptKeys] = useState<Set<string>>(() => new Set());
  const [liveResult, setLiveResult] = useState<{ text: string; presetId: string; data: EngineQuickTextResult } | null>(null);
  const [running, setRunning] = useState(false);

  const areaRef = useRef<HTMLTextAreaElement>(null);
  const reqId = useRef(0);

  useEffect(() => {
    if (!open) return;
    setText(initialText);
    setPresetName(initialPreset);
    setKeptKeys(new Set());
    setLiveResult(null);
    const prev = document.activeElement as HTMLElement | null;
    areaRef.current?.focus();
    return () => {
      if (prev?.isConnected) prev.focus();
    };
  }, [open, initialText, initialPreset]);

  useEffect(() => {
    if (!open) return;
    const onKey = (ev: KeyboardEvent) => {
      if (ev.key === "Escape" && !ev.defaultPrevented) {
        ev.preventDefault();
        onClose();
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [open, onClose]);

  const preset = useMemo(
    () => presets.find((p) => p.name === presetName) ?? presets[0],
    [presets, presetName],
  );
  const enginePreset = preset ? (presetEngineId(preset.name) ?? preset.id) : "";
  const tooLong = text.length > MAX_QUICK_TEXT;

  useEffect(() => {
    if (!open) return;
    const ext = extEngine();
    if (!ext?.redactText || !text.trim() || tooLong) {
      reqId.current++;
      setRunning(false);
      setLiveResult(null);
      return;
    }
    const id = ++reqId.current;
    const input = text;
    const pid = enginePreset;
    setRunning(true);
    void ext
      .redactText(input, pid)
      .then((raw) => {
        if (reqId.current !== id) return;
        setLiveResult({ text: input, presetId: pid, data: normalizeQuickTextResult(raw) });
        setRunning(false);
      })
      .catch(() => {
        if (reqId.current !== id) return;
        setLiveResult(null);
        setRunning(false);
      });
  }, [open, text, enginePreset, tooLong]);

  const localHits = useMemo(
    () => (open && !tooLong ? detectLocally(text, preset, rulesets, models, categories) : []),
    [open, tooLong, text, preset, rulesets, models, categories],
  );

  const liveMatchesCurrent = liveResult && liveResult.text === text && liveResult.presetId === enginePreset;

  const hits: QuickHit[] = useMemo(() => {
    if (liveMatchesCurrent && liveResult.data.findings) {
      return dedupeHits(
        liveResult.data.findings
          .filter((f) => f.action !== "keep")
          .map((f) => {
            const val = f.text || text.slice(f.start, f.end);
            const replacement =
              f.action === "delete"
                ? ""
                : f.replacement ||
                  (f.action === "placeholder" || f.action === "ph"
                    ? categoryPlaceholder(categories, f.category)
                    : replacementFor(preset, f.category, val, categories));
            return {
              key: `${f.start}:${f.end}:${f.category}`,
              start: f.start,
              end: f.end,
              category: f.category,
              label: categoryName(categories, f.category),
              text: val,
              replacement,
            };
          }),
      );
    }
    return localHits;
  }, [liveMatchesCurrent, liveResult, text, categories, preset, localHits]);

  const redactedText = useMemo(() => {
    if (!text) return "";
    if (liveMatchesCurrent && keptKeys.size === 0) {
      return liveResult.data.redactedText;
    }
    return buildRedactedText(text, hits, keptKeys);
  }, [text, liveMatchesCurrent, keptKeys, liveResult, hits]);

  const segments = useMemo(() => {
    const out: { text: string; hit: QuickHit | null }[] = [];
    let at = 0;
    for (const h of hits) {
      if (h.start > at) out.push({ text: text.slice(at, h.start), hit: null });
      out.push({ text: text.slice(h.start, h.end), hit: h });
      at = h.end;
    }
    if (at < text.length) out.push({ text: text.slice(at), hit: null });
    return out;
  }, [text, hits]);

  if (!open) return null;

  const toggleHit = (key: string) => {
    setKeptKeys((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  };

  const handleTextChange = (next: string) => {
    setText(next);
    setKeptKeys(new Set());
  };

  const handlePresetChange = (nextName: string) => {
    setPresetName(nextName);
    setKeptKeys(new Set());
  };

  const handleCopy = async () => {
    if (!text.trim() || tooLong) return;
    const ok = await copyToClipboard(redactedText);
    toast(ok ? "已复制脱敏文本" : "复制失败，请手动选中复制");
  };

  const keptCount = hits.filter((h) => keptKeys.has(h.key)).length;
  const redactedCount = hits.length - keptCount;

  return createPortal(
    <div className="local-layer" data-modal="quick-text">
      <div className="scrim" onClick={onClose} />
      <div className="modal qt-modal" role="dialog" aria-modal="true" aria-labelledby="qtTitle">
        <div className="qt-head">
          <div className="qt-head-left">
            <h3 id="qtTitle">快速文本脱敏</h3>
            <div className="ms">仅在内存实时处理，零文件写入磁盘</div>
          </div>
          <label className="qt-scheme">
            <span className="muted sm">方案</span>
            <select
              aria-label="选择脱敏方案"
              value={preset?.name ?? ""}
              onChange={(e) => handlePresetChange(e.target.value)}
            >
              {presets.map((p) => (
                <option key={p.id} value={p.name}>
                  {p.name}
                </option>
              ))}
            </select>
          </label>
        </div>

        <div className="qt-body">
          <div className="qt-input-head">
            <span className="qt-label">待脱敏文本</span>
            <div className="qt-tools">
              <button type="button" className="qt-link" onClick={() => handleTextChange(SAMPLE_QUICK_TEXT)}>
                填入示例
              </button>
              {text && (
                <button type="button" className="qt-link" onClick={() => handleTextChange("")}>
                  清空
                </button>
              )}
              <span className={tooLong ? "qt-count over num" : "qt-count muted num"}>
                {text.length.toLocaleString()} 字
              </span>
            </div>
          </div>

          <textarea
            ref={areaRef}
            id="qtInput"
            className="qt-textarea"
            aria-label="待脱敏文本"
            placeholder="粘贴或输入文本（手机号、邮箱、身份证、银行卡、IP 等），即刻生成本地脱敏结果"
            value={text}
            onChange={(e) => handleTextChange(e.target.value)}
          />

          {tooLong && (
            <div className="qt-warn" role="alert">
              文本超过单次快速处理上限（256 KB），请分段粘贴或保存为文件后拖入首页处理。
            </div>
          )}

          {!tooLong && text.trim() && (
            <div className="qt-grid">
              <section className="qt-pane" aria-label="识别命中与开关">
                <div className="qt-pane-head">
                  <span className="qt-label">识别命中</span>
                  <span className="muted sm num">
                    {running ? "识别中…" : hits.length ? `涂抹 ${redactedCount} · 保留 ${keptCount}` : "未识别到敏感项"}
                  </span>
                </div>
                <div className="qt-hl" aria-label="高亮原文">
                  {segments.map((s, i) => {
                    if (!s.hit) return <span key={i}>{s.text}</span>;
                    const kept = keptKeys.has(s.hit.key);
                    return (
                      <button
                        key={s.hit.key}
                        type="button"
                        className={kept ? "qt-mark kept" : "qt-mark"}
                        style={categoryColor(s.hit.category)}
                        aria-pressed={!kept}
                        onClick={() => toggleHit(s.hit!.key)}
                        title={`${s.hit.label} · 点击切换${kept ? "涂抹" : "保留"}`}
                      >
                        {s.text}
                      </button>
                    );
                  })}
                </div>
                {hits.length > 0 && (
                  <ul className="qt-hits" aria-label="敏感项开关列表">
                    {hits.map((h) => {
                      const kept = keptKeys.has(h.key);
                      return (
                        <li key={h.key} className={kept ? "qt-hit kept" : "qt-hit"} style={categoryColor(h.category)}>
                          <Swatch category={h.category} />
                          <span className="qt-hit-val" title={h.text}>
                            {h.text}
                          </span>
                          <span className="qt-hit-cat muted sm">{h.label}</span>
                          <button
                            type="button"
                            className={kept ? "qt-toggle" : "qt-toggle on"}
                            aria-pressed={!kept}
                            aria-label={`${h.text}：${kept ? "保留" : "涂抹"}`}
                            onClick={() => toggleHit(h.key)}
                          >
                            {kept ? "已保留" : "涂抹"}
                          </button>
                        </li>
                      );
                    })}
                  </ul>
                )}
              </section>

              <section className="qt-pane" aria-label="脱敏后文本预览">
                <div className="qt-pane-head">
                  <span className="qt-label">脱敏后文本</span>
                  <Pill tone="ok">可安全复制</Pill>
                </div>
                <pre className="qt-out" data-qt="output">
                  {redactedText}
                </pre>
              </section>
            </div>
          )}
        </div>

        <div className="qt-foot">
          <span className="qt-safe">
            <Icon name="shield" size={14} />
            <span>本机内存处理 · 不写入磁盘</span>
          </span>
          <div className="qt-foot-acts">
            <Button variant="ghost" onClick={onClose}>
              关闭
            </Button>
            <Button variant="primary" icon="copy" disabled={!text.trim() || tooLong} onClick={() => void handleCopy()}>
              复制脱敏文本
            </Button>
          </div>
        </div>
      </div>
    </div>,
    portalHost(),
  );
}
