import { useEffect, useState } from "react";
import { createPortal } from "react-dom";
import { errorText } from "../../actions/live";
import { goTo } from "../../actions/navigation";
import { startReview } from "../../actions/review";
import { revealOutput } from "../../actions/single";
import { countFiles, exportedCount, openFileCount } from "../../domain/batch";
import { fmt } from "../../domain/format";
import type { Batch, BatchSummary, ManifestFile } from "../../domain/types";
import { toast } from "../../overlay/store";
import { Button, Center, Icon, LinkButton, Pill, ResultCard } from "../../ui";
import {
  copyToClipboard,
  extEngine,
  isTextFormat,
  normalizeOutputPreview,
  portalHost,
} from "../shared/extEngine";

function BatchPreviewModal({
  open,
  batch,
  exported,
  onClose,
}: {
  open: boolean;
  batch: BatchSummary;
  exported: ManifestFile[];
  onClose: () => void;
}) {
  const liveJobs = (batch as Partial<Batch>).live?.jobs;
  const [selected, setSelected] = useState<number>(0);
  const [preview, setPreview] = useState<{ text: string; truncated: boolean } | null>(null);
  const [loading, setLoading] = useState(false);

  const file = exported[selected] ?? exported[0];
  const jobId = file && liveJobs ? liveJobs[file.i] : undefined;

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

  useEffect(() => {
    if (!open || !file) return;
    let alive = true;
    const ext = extEngine();
    if (jobId && ext?.outputPreview && isTextFormat(file.ext)) {
      setLoading(true);
      setPreview(null);
      void ext
        .outputPreview(jobId)
        .then((raw) => {
          if (!alive) return;
          const p = normalizeOutputPreview(raw);
          setPreview(p.previewable && p.text ? { text: p.text, truncated: !!p.truncated } : null);
          setLoading(false);
        })
        .catch(() => {
          if (!alive) return;
          setPreview(null);
          setLoading(false);
        });
    } else {
      setLoading(false);
      setPreview(null);
    }
    return () => {
      alive = false;
    };
  }, [open, file, jobId]);

  if (!open) return null;

  const copyCurrent = async () => {
    if (!preview?.text) return;
    try {
      const ok = await copyToClipboard(preview.text);
      if (!ok) toast("复制失败，请手动选中复制");
      else if (preview.truncated) toast("已复制脱敏文本（仅前段，全文请查看导出文件）");
      else toast("已复制脱敏文本");
    } catch (err) {
      toast(errorText(err));
    }
  };

  return createPortal(
    <div className="local-layer" data-modal="batch-preview">
      <div className="scrim" onClick={onClose} />
      <div className="modal op-modal" role="dialog" aria-modal="true" aria-labelledby="bpTitle">
        <div className="op-head">
          <div className="op-head-left">
            <h3 id="bpTitle">已导出成品预览</h3>
            <div className="ms op-file">
              <Icon name="folder" size={13} />
              <span>{batch.out} · 共 {fmt(exported.length)} 份已导出</span>
            </div>
          </div>
          <Pill tone="ok">已通过输出验证</Pill>
        </div>

        <div className="op-body bp-body">
          <ul className="bp-list" aria-label="已导出文件列表">
            {exported.slice(0, 20).map((f, idx) => (
              <li key={f.id}>
                <button
                  type="button"
                  className={idx === selected ? "bp-item on" : "bp-item"}
                  aria-current={idx === selected || undefined}
                  onClick={() => setSelected(idx)}
                >
                  <span className="bp-name">{f.outputName || `${f.id}.${f.ext}`}</span>
                  <span className="bp-meta">
                    <span className="op-ext">{f.ext.toUpperCase()}</span>
                    {f.st === "partial" && <Pill tone="warn">部分</Pill>}
                  </span>
                </button>
              </li>
            ))}
          </ul>

          {file && (
            <div className="bp-detail">
              <div className="op-meta">
                <span>文件 <strong>{file.outputName || `${file.id}.${file.ext}`}</strong></span>
                <span>格式 <strong className="op-ext">{file.ext.toUpperCase()}</strong></span>
                {file.sha && (
                  <span className="op-sha mono" title={file.sha}>
                    SHA-256 {file.sha.slice(0, 12)}…
                  </span>
                )}
              </div>
              {loading && <div className="op-empty muted">正在读取已验证导出文本…</div>}
              {!loading && preview && (
                <>
                  {preview.truncated && (
                    <div className="op-bar">
                      <span className="muted sm">来自已验证导出文件（只读）</span>
                      <Pill tone="warn">仅展示前段内容</Pill>
                    </div>
                  )}
                  <pre className="op-pre" data-op="text">
                    {preview.text}
                  </pre>
                </>
              )}
              {!loading && !preview && (
                <div className="op-summary">
                  <div className="op-summary-ic">
                    <Icon name="check" size={18} strokeWidth={2.2} />
                  </div>
                  <div className="op-summary-title">已完成脱敏并通过输出验证</div>
                  <div className="op-summary-sub">
                    {file.st === "partial" ? "含未检查图像（部分结果），可在导出文件夹中查看" : "原文件未改动，成品已保存至导出目录"}
                  </div>
                </div>
              )}
            </div>
          )}
        </div>

        <div className="op-foot">
          <span className="muted sm">只读预览 · 原文件保持未修改</span>
          <div className="op-foot-acts">
            {preview && (
              <Button icon="copy" onClick={() => void copyCurrent()}>
                复制脱敏文本
              </Button>
            )}
            <Button icon="folder" onClick={revealOutput}>
              打开导出文件夹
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

/** How a batch ended: how many files were exported and why the rest were not. */
export function ResultPage({ batch: B, onManifest }: { batch: BatchSummary; onManifest: () => void }) {
  const [previewOpen, setPreviewOpen] = useState(false);
  const c = countFiles(B.files);
  const out = exportedCount(c);
  const missing = B.n - out;
  const open = openFileCount(B.files);
  const all = !missing && !c.partial;
  const exported = B.files.filter((f) => f.st === "done" || f.st === "partial");
  const stats = [
    { value: fmt(c.done), label: "已导出" }, { value: fmt(c.partial), label: "部分结果" }, { value: fmt(open), label: "待你处理" },
    { value: fmt(c.skip), label: "已跳过" }, { value: fmt(c.bad + c.held - open), label: "无法处理" },
  ].filter((s, i) => s.value !== "0" || !i);
  return (
    <Center>
      <ResultCard
        warn={!all}
        title={all ? "已全部导出" : "已导出 " + fmt(out) + " / " + fmt(B.n)}
        subtitle={
          <div className="fn">
            <Icon name="folder" size={13} />
            {B.out}
          </div>
        }
        stats={stats}
        note={
          missing > 0 && (
            <div className="muted sm" style={{ margin: "-10px 0 22px" }}>
              未导出 {fmt(missing)} 份
              {open ? (
                <>
                  ，其中 {fmt(open)} 份待你处理 <LinkButton onClick={() => startReview(null)}>去处理</LinkButton>
                </>
              ) : (
                "，原因见清单"
              )}
            </div>
          )
        }
        disclaimer
      >
        <div className="acts">
          <Button variant="primary" icon="folder" onClick={revealOutput}>
            打开导出文件夹
          </Button>
          <Button icon="list" onClick={onManifest}>
            查看清单
          </Button>
        </div>
        <div className="acts acts-sec">
          {exported.length > 0 && (
            <Button className="done-sec-btn" variant="ghost" icon="eye" onClick={() => setPreviewOpen(true)}>
              预览成品
            </Button>
          )}
          <LinkButton onClick={() => goTo("home")}>再处理一份</LinkButton>
        </div>
      </ResultCard>
      <BatchPreviewModal open={previewOpen} batch={B} exported={exported} onClose={() => setPreviewOpen(false)} />
    </Center>
  );
}
