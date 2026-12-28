import { useEffect, useRef, useState } from "react";
import { decideItem, setReviewMode, stepReview, undoReview } from "../../actions/review";
import { currentItem } from "../../domain/review";
import { NO_DOCUMENT_GROUPS } from "../../domain/catalog";
import type { Batch } from "../../domain/types";
import { hasDialog } from "../../overlay/store";
import { useAppState } from "../../store";
import { Segmented } from "../../ui";
import { BatchValueGroups } from "../batch/BatchValueGroups";
import { ReviewDocument } from "./ReviewDocument";
import { ReviewDone } from "./ReviewDone";
import { ReviewPanel } from "./ReviewPanel";
import { ReviewQueue } from "./ReviewQueue";

type ReviewTab = "items" | "groups";

const REVIEW_TABS: { value: ReviewTab; label: string }[] = [
  { value: "items", label: "逐项复核" },
  { value: "groups", label: "按相同敏感词" },
];

/** Review of the batch's exceptions: queue on the left, the document in the middle, the decision on the right, plus same-value batch review. */
export function ReviewPage({ batch: B }: { batch: Batch }) {
  const mode = useAppState((s) => s.docMode);
  const [tab, setTab] = useState<ReviewTab>("items");
  const it = currentItem(B);
  const pwdRef = useRef<HTMLInputElement>(null);

  /** Deciding a locked file needs its password first. */
  const decide = (k: string) => {
    if (k === "pwd" && pwdRef.current && !pwdRef.current.value) {
      pwdRef.current.focus();
      return;
    }
    decideItem(k);
  };

  useEffect(() => {
    if (tab === "items") pwdRef.current?.focus({ preventScroll: true });
  }, [it?.key, tab]);

  // Keyboard: J/K to move, A/B (or 1/2) to decide, E/C for the view, ⌘Z to undo.
  const latest = useRef({ B, decide, mode, tab });
  latest.current = { B, decide, mode, tab };
  useEffect(() => {
    const onKey = (ev: KeyboardEvent) => {
      if (ev.defaultPrevented || hasDialog() || latest.current.tab !== "items") return;
      const { B: batch, decide: decideNow, mode: viewMode } = latest.current;
      const target = ev.target as HTMLInputElement | null;
      if (target?.id === "rvPwd" && ev.key === "Enter") { ev.preventDefault(); decideNow("pwd"); return; }
      if (target?.tagName === "INPUT" && target.type !== "checkbox") return;
      const k = ev.key.toLowerCase();
      if ((ev.metaKey || ev.ctrlKey) && k === "z") { ev.preventDefault(); undoReview(); return; }
      if (ev.metaKey || ev.ctrlKey) return;
      if (k === "j" || ev.key === "ArrowDown") { ev.preventDefault(); stepReview(1); }
      else if (k === "k" || ev.key === "ArrowUp") { ev.preventDefault(); stepReview(-1); }
      else if (["1", "2", "a", "b"].includes(k)) {
        const cur = currentItem(batch);
        const act = cur && batch.groups[cur.gi]!.acts["1a".includes(k) ? 0 : 1];
        if (act) decideNow(act.k);
      } else if (k === "e") setReviewMode(viewMode === "orig" ? "fx" : "orig");
      else if (k === "c") setReviewMode(viewMode === "cmp" ? "orig" : "cmp");
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, []);

  const cmp = tab === "items" && !!it && mode === "cmp" && !NO_DOCUMENT_GROUPS.includes(it.gid);
  return (
    <div className="rvw-shell">
      <div className="rvw-bar">
        <Segmented value={tab} onChange={setTab} options={REVIEW_TABS} label="复核视角" />
        <span className="rvw-bar-hint muted sm">
          {tab === "groups" ? "一次决定全批次相同敏感词，跳过已进入导出的文件" : "J/K 切换 · A/B 决策 · ⌘Z 撤销"}
        </span>
      </div>
      {tab === "groups" ? (
        <div className="rvw-groups-pane">
          <div className="rvw-groups-inner">
            <BatchValueGroups batch={B} maxInitial={12} />
          </div>
        </div>
      ) : (
        <div className={["rvw", !it && "fin", cmp && "cmp"].filter(Boolean).join(" ")}>
          <ReviewQueue batch={B} />
          {it ? (
            <>
              <ReviewDocument batch={B} item={it} mode={mode} onMode={setReviewMode} />
              <ReviewPanel batch={B} item={it} onDecide={decide} pwdRef={pwdRef} onOpenGroups={() => setTab("groups")} />
            </>
          ) : (
            <ReviewDone batch={B} />
          )}
        </div>
      )}
    </div>
  );
}
