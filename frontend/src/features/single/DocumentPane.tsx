import { useCallback, useEffect, useMemo, useRef, useState, type RefObject } from "react";
import { clearReveal, openRevealedHit, setCurrentPage, showKeyboardHelp, undoSingle } from "../../actions/single";
import { findDocumentMatches } from "../../domain/single";
import type { Single, ViewMode } from "../../domain/types";
import { Icon, IconButton, Segmented } from "../../ui";
import { tip } from "../../ui/tip";
import { DocumentView } from "./document/DocumentView";
import { DocSearchContext } from "./document/searchContext";
import { setSelectionPopover } from "./selection";
import { useCurrentPage, useFitCompare } from "./useDocumentViewport";

interface DocumentPaneProps {
  single: Single;
  undoCount: number;
  scrollRef: RefObject<HTMLDivElement>;
  onMode: (m: ViewMode) => void;
}

/** Toolbar, toggleable in-document search (⌘F), and the scrolling document. */
export function DocumentPane({ single, undoCount, scrollRef, onMode }: DocumentPaneProps) {
  const cmp = single.mode === "cmp";
  useFitCompare(scrollRef, cmp);
  useCurrentPage(scrollRef, setCurrentPage);

  const [searchOpen, setSearchOpen] = useState(false);
  const [rawQuery, setRawQuery] = useState("");
  const [matchIdx, setMatchIdx] = useState(0);
  const searchInputRef = useRef<HTMLInputElement>(null);

  // Reset search state when switching to a different document run.
  useEffect(() => {
    setSearchOpen(false);
    setRawQuery("");
    setMatchIdx(0);
  }, [single.runId]);

  const closeSearch = useCallback(() => {
    setSearchOpen(false);
    setRawQuery("");
    setMatchIdx(0);
  }, []);

  const openSearch = useCallback(() => {
    setSearchOpen(true);
    requestAnimationFrame(() => {
      searchInputRef.current?.focus();
      searchInputRef.current?.select();
    });
  }, []);

  const toggleSearch = useCallback(() => {
    if (searchOpen) closeSearch();
    else openSearch();
  }, [searchOpen, closeSearch, openSearch]);

  // ⌘F / Ctrl+F opens in-doc search; Escape closes it before clearing hit focus.
  useEffect(() => {
    const onKey = (ev: KeyboardEvent) => {
      const k = ev.key.toLowerCase();
      if ((ev.metaKey || ev.ctrlKey) && k === "f") {
        ev.preventDefault();
        openSearch();
        return;
      }
      if (ev.key === "Escape" && searchOpen && !ev.defaultPrevented) {
        ev.preventDefault();
        closeSearch();
      }
    };
    document.addEventListener("keydown", onKey, true);
    return () => document.removeEventListener("keydown", onKey, true);
  }, [searchOpen, openSearch, closeSearch]);

  const query = searchOpen ? rawQuery.trim().toLowerCase() : "";
  const matches = useMemo(() => (query ? findDocumentMatches(single, query) : []), [single, query]);
  const safeIdx = matches.length ? ((matchIdx % matches.length) + matches.length) % matches.length : 0;
  const activeMatch = matches[safeIdx] ?? null;

  const stepMatch = useCallback(
    (delta: number) => {
      if (!matches.length) return;
      setMatchIdx((i) => (((i % matches.length) + matches.length + delta) % matches.length));
    },
    [matches.length],
  );

  // Scroll the active search match into view when navigating matches.
  useEffect(() => {
    if (!activeMatch) return;
    const el =
      document.querySelector<HTMLElement>('[data-find-cur="1"]') ??
      (activeMatch.kind === "hit" ? document.getElementById("h" + activeMatch.hitId) : null) ??
      document.getElementById("pg" + activeMatch.page);
    el?.scrollIntoView?.({ block: "center", behavior: "smooth" });
  }, [activeMatch]);

  const searchCtx = useMemo(() => ({ query, matches, activeMatch }), [query, matches, activeMatch]);

  // A hit chosen from the list or the keyboard is scrolled into view, then its popover opens.
  const reveal = single.reveal;
  const revealTimer = useRef<ReturnType<typeof setTimeout>>();
  useEffect(() => () => clearTimeout(revealTimer.current), []);
  useEffect(() => {
    if (!reveal) return;
    clearTimeout(revealTimer.current);
    clearReveal();
    document.getElementById("h" + reveal.id)?.scrollIntoView({ block: "center", behavior: "smooth" });
    revealTimer.current = setTimeout(() => {
      if (document.getElementById("h" + reveal.id)) openRevealedHit(reveal.id);
    }, 260);
  }, [reveal]);

  return (
    <div className="docwrap">
      <div className="doc-tools">
        <Segmented
          label="视图"
          value={single.mode}
          onChange={onMode}
          options={[
            { value: "orig", label: "原文" },
            { value: "fx", label: "效果" },
            { value: "cmp", label: "对比", icon: "columns", tooltip: "左右对比 C" },
          ]}
        />
        <span className="sp" />
        {single.mode === "orig" ? (
          <span className="tool-hint">
            <Icon name="mark" size={14} />
            {single.live?.raster ? "点击框线可保留或涂抹" : "选中文字可补充涂抹"}
          </span>
        ) : (
          <span className="tool-hint" tabIndex={0} {...tip("按当前决定模拟，导出后以验证结果为准", { align: "end" })}>
            <Icon name="info" size={14} />
            效果为预览
          </span>
        )}
        <IconButton
          icon="search"
          size={16}
          label="文档内查找"
          tooltip="查找 ⌘F"
          tooltipAlign="end"
          aria-pressed={searchOpen}
          className={searchOpen ? "on" : undefined}
          onClick={toggleSearch}
        />
        <IconButton icon="undo" size={17} label="撤销" tooltip="撤销 ⌘Z" tooltipAlign="end" disabled={!undoCount} style={undoCount ? undefined : { opacity: 0.35 }} onClick={undoSingle} />
        <IconButton icon="kbd" label="快捷键" tooltip="快捷键" tooltipAlign="end" onClick={(e) => showKeyboardHelp(e.currentTarget)} />
      </div>
      {searchOpen && (
        <div className="doc-find" role="search" aria-label="文档内查找">
          <Icon name="search" size={14} />
          <input
            ref={searchInputRef}
            type="search"
            value={rawQuery}
            aria-label="查找文档内容"
            placeholder="查找文档中的文字或命中…"
            onChange={(e) => {
              setRawQuery(e.target.value);
              setMatchIdx(0);
            }}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                e.preventDefault();
                stepMatch(e.shiftKey ? -1 : 1);
              } else if (e.key === "Escape") {
                e.preventDefault();
                e.stopPropagation();
                closeSearch();
              }
            }}
          />
          <span className="doc-find-count num" aria-live="polite">
            {query ? (matches.length ? `${safeIdx + 1} / ${matches.length}` : "无匹配") : ""}
          </span>
          <IconButton icon="chev-l" size={15} label="上一处匹配" disabled={!matches.length} onClick={() => stepMatch(-1)} />
          <IconButton icon="chev-r" size={15} label="下一处匹配" disabled={!matches.length} onClick={() => stepMatch(1)} />
          <IconButton icon="x" size={15} label="关闭查找" onClick={closeSearch} />
        </div>
      )}
      <DocSearchContext.Provider value={searchCtx}>
        <DocumentScroll single={single} scrollRef={scrollRef} cmp={cmp} />
      </DocSearchContext.Provider>
    </div>
  );
}

function DocumentScroll({ single, scrollRef, cmp }: { single: Single; scrollRef: RefObject<HTMLDivElement>; cmp: boolean }) {
  return (
    <div ref={scrollRef} className={cmp ? "doc-scroll cmpv" : "doc-scroll"} id="docScroll" onMouseUp={setSelectionPopover}>
      <DocumentView single={single} />
    </div>
  );
}
