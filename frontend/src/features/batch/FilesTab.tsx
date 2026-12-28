import { memo, useEffect, useMemo, useRef, useState } from "react";
import { openBatchFile, setFileFilter, setFileQuery } from "../../actions/batch";
import { FILE_STATUS } from "../../domain/catalog";
import { matchesFileFilter } from "../../domain/batch";
import { fmt } from "../../domain/format";
import type { Batch, BatchFile, FileFilter } from "../../domain/types";
import { Empty, FilterChips, Icon, Pill, SearchBox } from "../../ui";
import type { PillTone } from "../../ui";

const FILTERS: { value: FileFilter; label: string }[] = [
  { value: "all", label: "全部" }, { value: "done", label: "已导出" }, { value: "run", label: "进行中" }, { value: "wait", label: "待你处理" }, { value: "bad", label: "未导出" },
];

/** Fixed row height and overscan for virtual scrolling large batches (1,000–10,000+ files). */
export const FILE_ROW_HEIGHT = 40;
const OVERSCAN = 6;
const DEFAULT_VIEWPORT_HEIGHT = 440;

/** Search box and filter chips above the file table. */
export function FilesToolbar({ batch: B }: { batch: Batch }) {
  // The box keeps what was typed; the batch keeps the trimmed query.
  const [text, setText] = useState(B.q);
  const counts = useMemo(
    () => FILTERS.map((f) => ({ ...f, count: B.files.filter((x) => matchesFileFilter(x, f.value, B.q)).length })),
    [B.files, B.q],
  );
  return (
    <div className="ftools">
      <SearchBox value={text} label="搜索文件" onChange={(v) => { setText(v); setFileQuery(v); }} />
      <span id="fchips">
        <FilterChips options={counts} value={B.ff} onChange={setFileFilter} />
      </span>
    </div>
  );
}

function FileColGroup() {
  return (
    <colgroup>
      <col className="ftbl-c-id" />
      <col className="ftbl-c-name" />
      <col className="ftbl-c-pages" />
      <col className="ftbl-c-hits" />
      <col className="ftbl-c-status" />
      <col className="ftbl-c-go" />
    </colgroup>
  );
}

const FileRow = memo(function FileRow({ file: f }: { file: BatchFile }) {
  const [label, tone] = FILE_STATUS[f.st];
  const hits = Object.values(f.h).reduce((a, b) => a + b, 0);
  return (
    <tr
      className="cl ftbl-vrow"
      tabIndex={0}
      onClick={() => openBatchFile(f.i)}
      onKeyDown={(e) => {
        if (e.key === "Enter" || e.key === " ") {
          e.preventDefault();
          openBatchFile(f.i);
        }
      }}
    >
      <td className="mono muted">{f.id}</td>
      <td className="nm" title={f.name}>{f.name}</td>
      <td className="r num muted">{fmt(f.pages)}</td>
      <td className="r num">{f.det && f.st !== "bad" ? fmt(hits) : <span className="muted">—</span>}</td>
      <td className="ftbl-st">
        <Pill tone={(tone || undefined) as PillTone | undefined} dot={f.st === "proc"}>
          {label}
          {f.reason ? " · " + f.reason : ""}
        </Pill>
      </td>
      <td className="r" style={{ color: "var(--faint)" }}>
        <Icon name="chev-r" size={15} />
      </td>
    </tr>
  );
});

/** Virtualized file table: renders only the visible window + overscan so 10,000-file batches keep bounded DOM nodes (AR-11). */
export function FilesTab({ batch: B }: { batch: Batch }) {
  const rows = useMemo(() => B.files.filter((f) => matchesFileFilter(f, B.ff, B.q)), [B.files, B.ff, B.q]);
  const viewportRef = useRef<HTMLDivElement>(null);
  const [scrollTop, setScrollTop] = useState(0);
  const [viewportHeight, setViewportHeight] = useState(DEFAULT_VIEWPORT_HEIGHT);

  // Reset scroll offset when filter or search query changes so results start at the top.
  useEffect(() => {
    setScrollTop(0);
    if (viewportRef.current) viewportRef.current.scrollTop = 0;
  }, [B.ff, B.q]);

  // Track real container height in browser while keeping a clean fallback in jsdom.
  useEffect(() => {
    const el = viewportRef.current;
    if (!el) return;
    const measure = () => {
      if (el.clientHeight > 0) setViewportHeight(el.clientHeight);
    };
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, [rows.length]);

  if (!rows.length) return <Empty>没有匹配的文件</Empty>;

  const totalHeight = rows.length * FILE_ROW_HEIGHT;
  const maxScroll = Math.max(0, totalHeight - viewportHeight);
  const clampedScroll = Math.min(scrollTop, maxScroll);
  const start = Math.max(0, Math.floor(clampedScroll / FILE_ROW_HEIGHT) - OVERSCAN);
  const visibleCount = Math.ceil(viewportHeight / FILE_ROW_HEIGHT);
  const end = Math.min(rows.length, start + visibleCount + OVERSCAN * 2);
  const visibleRows = rows.slice(start, end);
  const offsetY = start * FILE_ROW_HEIGHT;

  return (
    <div className="ftbl-card" data-virtualized="true" data-total-rows={rows.length}>
      <table className="tbl ftbl-head">
        <FileColGroup />
        <thead>
          <tr>
            <th>编号</th>
            <th>文件</th>
            <th className="r">页</th>
            <th className="r">命中</th>
            <th>状态</th>
            <th></th>
          </tr>
        </thead>
      </table>
      <div
        ref={viewportRef}
        className="ftbl-viewport"
        role="region"
        aria-label="文件列表"
        tabIndex={0}
        onScroll={(e) => setScrollTop(e.currentTarget.scrollTop)}
      >
        <div className="ftbl-canvas" style={{ height: totalHeight }}>
          <table className="tbl ftbl-body" style={{ transform: `translateY(${offsetY}px)` }}>
            <FileColGroup />
            <tbody>
              {visibleRows.map((f) => (
                <FileRow key={f.i} file={f} />
              ))}
            </tbody>
          </table>
        </div>
      </div>
      <div className="ftbl-foot">
        <span className="num">
          共 {fmt(rows.length)} 份
          {rows.length > visibleRows.length ? ` · 当前渲染 ${fmt(start + 1)}–${fmt(end)}` : ""}
        </span>
      </div>
    </div>
  );
}
