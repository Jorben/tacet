import { useEffect, useState } from "react";
import { createPortal } from "react-dom";
import { revealOutput } from "../../actions/single";
import { fmt, outputName } from "../../domain/format";
import { keptImageCount, redactedCount } from "../../domain/single";
import type { Single } from "../../domain/types";
import { toast } from "../../overlay/store";
import { useAppState } from "../../store";
import { Button, Icon, Pill } from "../../ui";
import {
  copyToClipboard,
  extEngine,
  isTextFormat,
  normalizeOutputPreview,
  portalHost,
  renderDemoRedactedText,
  type EngineOutputPreview,
} from "../shared/extEngine";

interface OutputPreviewModalProps {
  open: boolean;
  single: Single;
  onClose: () => void;
}

type PreviewState =
  | { kind: "loading" }
  | { kind: "ready"; text: string; truncated: boolean; bytes?: number; digest?: string; source: "live" | "demo" }
  | { kind: "summary"; digest?: string; reason?: string };

/** Read-only preview modal of the validated exported output for SingleDone. */
export function OutputPreviewModal({ open, single, onClose }: OutputPreviewModalProps) {
  const categories = useAppState((s) => s.categories);
  const [state, setState] = useState<PreviewState>({ kind: "loading" });

  const outFile = single.live ? (single.live.output || outputName(single.name, single.ext)) : outputName(single.name, single.ext);
  const red = redactedCount(single);
  const kept = single.hits.length - red;
  const keptImages = keptImageCount(single);
  const partial = keptImages > 0;
  const textBased = isTextFormat(single.ext);

  useEffect(() => {
    if (!open) return;
    let alive = true;
    const ext = extEngine();
    const job = single.live?.job;
    const fallbackText = renderDemoRedactedText(single, categories);

    if (job && ext?.outputPreview) {
      setState({ kind: "loading" });
      void ext
        .outputPreview(job)
        .then((raw) => {
          if (!alive) return;
          const p: EngineOutputPreview = normalizeOutputPreview(raw);
          if (p.text) {
            setState({
              kind: "ready",
              text: p.text,
              truncated: !!p.truncated,
              bytes: p.bytes,
              digest: p.digest || single.live?.digest,
              source: "live",
            });
          } else if (fallbackText) {
            setState({
              kind: "ready",
              text: fallbackText,
              truncated: !!single.live?.truncated,
              digest: p.digest || single.live?.digest,
              source: "demo",
            });
          } else {
            setState({ kind: "summary", digest: p.digest || single.live?.digest });
          }
        })
        .catch(() => {
          if (!alive) return;
          if (fallbackText) {
            setState({
              kind: "ready",
              text: fallbackText,
              truncated: !!single.live?.truncated,
              digest: single.live?.digest,
              source: "demo",
            });
          } else {
            setState({ kind: "summary", digest: single.live?.digest, reason: "该格式为二进制成品，请在文件管理器中打开查看完整版式。" });
          }
        });
    } else if (fallbackText) {
      setState({
        kind: "ready",
        text: fallbackText,
        truncated: !!single.live?.truncated,
        digest: single.live?.digest,
        source: "demo",
      });
    } else {
      setState({ kind: "summary", digest: single.live?.digest });
    }

    return () => {
      alive = false;
    };
  }, [open, single, categories]);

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

  if (!open) return null;

  const copyText = async () => {
    if (state.kind !== "ready" || !state.text) return;
    const ok = await copyToClipboard(state.text);
    toast(ok ? "已复制脱敏文本" : "复制失败，请手动选中复制");
  };

  const digest = state.kind === "ready" || state.kind === "summary" ? state.digest : single.live?.digest;

  return createPortal(
    <div className="local-layer" data-modal="output-preview">
      <div className="scrim" onClick={onClose} />
      <div className="modal op-modal" role="dialog" aria-modal="true" aria-labelledby="opTitle">
        <div className="op-head">
          <div className="op-head-left">
            <h3 id="opTitle">最终成品预览</h3>
            <div className="ms op-file">
              <Icon name="file" size={13} />
              <span>{outFile}</span>
            </div>
          </div>
          <Pill tone={partial ? "warn" : "ok"}>{partial ? "部分结果" : "已通过输出验证"}</Pill>
        </div>

        <div className="op-meta">
          <span>涂抹 <strong className="num">{fmt(red)}</strong> 处</span>
          <span>保留 <strong className="num">{fmt(kept)}</strong> 处</span>
          <span>格式 <strong className="op-ext">{single.ext.toUpperCase()}</strong></span>
          {digest && (
            <span className="op-sha mono" title={digest}>
              SHA-256 {digest.slice(0, 12)}…
            </span>
          )}
        </div>

        <div className="op-body">
          {state.kind === "loading" && (
            <div className="op-empty muted">正在读取已验证的导出成品…</div>
          )}
          {state.kind === "ready" && (
            <>
              <div className="op-bar">
                <span className="muted sm">
                  {state.source === "live" ? "来自已验证导出文件（只读）" : "按本次确认结果生成的脱敏预览（只读）"}
                </span>
                {state.truncated && <Pill tone="warn">仅展示前段内容</Pill>}
              </div>
              <pre className="op-pre" data-op="text">
                {state.text}
              </pre>
            </>
          )}
          {state.kind === "summary" && (
            <div className="op-summary">
              <div className="op-summary-ic">
                <Icon name="check" size={20} strokeWidth={2.2} />
              </div>
              <div className="op-summary-title">已完成脱敏并写入导出目录</div>
              <div className="op-summary-sub">
                {state.reason || `${single.out} / ${outFile}`}
              </div>
            </div>
          )}
        </div>

        <div className="op-foot">
          <span className="muted sm">只读预览 · 原文件保持未修改</span>
          <div className="op-foot-acts">
            {state.kind === "ready" && state.text && (textBased || state.source === "live" || state.source === "demo") && (
              <Button icon="copy" onClick={() => void copyText()}>
                复制脱敏文本
              </Button>
            )}
            <Button icon="folder" onClick={revealOutput}>
              打开所在位置
            </Button>
            <Button variant="primary" onClick={onClose}>
              关闭
            </Button>
          </div>
        </div>
      </div>
    </div>,
    portalHost(),
  );
}
