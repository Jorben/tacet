import { useEffect, useRef } from "react";
import { leaveBatchFile, reportLeftBatchFile } from "../../actions/batch";
import { openHistoryEntry, resumeSavedBatch } from "../../actions/home";
import { reopenLiveSingle, savedBatchId } from "../../actions/live";
import { goTo } from "../../actions/navigation";
import { returnToBatch } from "../../actions/single";
import type { HistoryEntry, HistoryStatus, View } from "../../domain/types";
import { closePop, openModal } from "../../overlay/store";
import { getState, store } from "../../store";
import { FileIcon, Icon, IconButton, Pill, type PillTone } from "../../ui";

const TONE: Record<HistoryStatus, PillTone | undefined> = {
  done: "ok",
  warn: "warn",
  run: "pri",
  keep: "ghost",
  idle: "pri",
  stop: "ghost",
  part: "ghost",
};

const MAX_ARCHIVED_PREVIEW = 4;

/** 1-click switch to an active/parked task (or open an archived result). */
function activateTask(entry: HistoryEntry): void {
  closePop();
  const s = getState();
  if (entry.live === "batch") {
    if (s.single?.from === "batch") {
      returnToBatch();
      return;
    }
    store.update((d) => { d.navStack = []; d.view = "batch"; });
    return;
  }
  if (entry.live === "single") {
    if (s.single?.from === "batch") {
      let left: ReturnType<typeof leaveBatchFile> = null;
      store.update((d) => { left = leaveBatchFile(d); d.navStack = []; d.view = "single"; });
      reportLeftBatchFile(left, "page");
      return;
    }
    store.update((d) => { d.navStack = []; d.view = "single"; });
    return;
  }
  if ((entry.park || entry.st === "keep") && entry.saved) {
    if (entry.k === "file" && savedBatchId(entry.saved)) {
      void reopenLiveSingle(entry.id);
      return;
    }
    if (entry.k === "batch" && savedBatchId(entry.saved)) {
      resumeSavedBatch(entry.id);
      return;
    }
  }
  openHistoryEntry(entry.id);
}

function TaskRow({ entry, isActive, onPick }: { entry: HistoryEntry; isActive: boolean; onPick: (e: HistoryEntry) => void }) {
  const scopeLabel = entry.live ? "当前屏幕" : isActive ? "后台 / 已暂存" : entry.when;
  return (
    <button type="button" className={entry.live ? "td-row current" : "td-row"} onClick={() => onPick(entry)}>
      {entry.k === "batch" ? (
        <span className="td-ic">
          <Icon name="layers" size={16} />
        </span>
      ) : (
        <FileIcon ext={entry.ext || "pdf"} />
      )}
      <span className="td-info">
        <span className="td-name" title={entry.name}>
          {entry.name}
        </span>
        <span className="td-meta">
          {entry.meta} · {scopeLabel}
        </span>
      </span>
      <Pill tone={TONE[entry.st] || "ghost"} dot={entry.st === "run"}>
        {entry.stl}
      </Pill>
    </button>
  );
}

interface TaskDrawerProps {
  active: HistoryEntry[];
  archived: HistoryEntry[];
  view: View;
  onClose: () => void;
}

/** Lightweight popover drawer anchored to the Rail separating Active/Pending tasks from Archived History. */
export function TaskDrawer({ active, archived, view, onClose }: TaskDrawerProps) {
  const ref = useRef<HTMLElement>(null);

  useEffect(() => {
    const onDown = (ev: MouseEvent) => {
      const target = ev.target as Element | null;
      if (!target) return;
      if (ref.current?.contains(target)) return;
      if (target.closest("#rail")) return;
      onClose();
    };
    const onKey = (ev: KeyboardEvent) => {
      if (ev.defaultPrevented) return;
      if (ev.key === "Escape") {
        ev.preventDefault();
        onClose();
      }
    };
    document.addEventListener("mousedown", onDown, true);
    document.addEventListener("keydown", onKey, true);
    return () => {
      document.removeEventListener("mousedown", onDown, true);
      document.removeEventListener("keydown", onKey, true);
    };
  }, [onClose]);

  const pick = (entry: HistoryEntry) => {
    onClose();
    activateTask(entry);
  };

  const recentArchived = archived.slice(0, MAX_ARCHIVED_PREVIEW);

  return (
    <aside ref={ref} id="taskDrawer" className="task-drawer" role="dialog" aria-label="任务中心">
      <div className="td-head">
        <span className="td-title">任务中心</span>
        {active.length > 0 && <span className="td-count num">{active.length}</span>}
        <span className="sp" />
        <IconButton icon="x" size={15} label="关闭任务中心" onClick={onClose} />
      </div>

      <div className="td-body">
        <div className="td-sec">
          <div className="td-sec-h">
            <span>进行中 / 待处理</span>
            <span className="num">{active.length}</span>
          </div>
          {active.length > 0 ? (
            <div className="td-list" data-section="active">
              {active.map((entry) => (
                <TaskRow key={entry.id} entry={entry} isActive onPick={pick} />
              ))}
            </div>
          ) : (
            <div className="td-empty">当前没有进行中或待处理任务</div>
          )}
        </div>

        <div className="td-sec td-sec-arch">
          <div className="td-sec-h">
            <span>已归档历史</span>
            <span className="num">{archived.length}</span>
            <span className="sp" />
            {archived.length > 0 && (
              <button
                type="button"
                className="td-link"
                onClick={() => {
                  onClose();
                  openModal({ type: "recent" });
                }}
              >
                查看全部
              </button>
            )}
          </div>
          {recentArchived.length > 0 ? (
            <div className="td-list" data-section="archived">
              {recentArchived.map((entry) => (
                <TaskRow key={entry.id} entry={entry} isActive={false} onPick={pick} />
              ))}
            </div>
          ) : (
            <div className="td-empty">暂无已归档记录</div>
          )}
        </div>
      </div>

      {view !== "home" && (
        <div className="td-foot">
          <button
            type="button"
            className="btn btn-s wide td-home-btn"
            onClick={() => {
              onClose();
              goTo("home");
            }}
          >
            <Icon name="plus" size={14} />
            返回首页 / 新建任务
          </button>
        </div>
      )}
    </aside>
  );
}
