import { useCallback, useEffect, useState } from "react";
import { takeFiles } from "../../actions/home";
import { isLive } from "../../actions/live";
import flowUrl from "../../assets/flow.webp";
import { hasDialog, openModal } from "../../overlay/store";
import { useAppState } from "../../store";
import { Icon, LOGO_URL, Page } from "../../ui";
import { HomeModelGuide } from "../models/HomeModelGuide";
import { DropZone, toIncoming } from "./DropZone";
import { HistoryRows } from "./HistoryRows";
import { QuickTextModal } from "./QuickTextModal";
import { useLiveHistory } from "./useLiveHistory";

/** Documents dropped anywhere outside the drop zone count too. */
function useWindowDrop() {
  useEffect(() => {
    const onDrop = (e: DragEvent) => {
      if (!isLive() && !(e.target as Element | null)?.closest?.("#drop") && e.dataTransfer) takeFiles(toIncoming(e.dataTransfer.files));
    };
    document.addEventListener("drop", onDrop);
    return () => document.removeEventListener("drop", onDrop);
  }, []);
}

function isEditableTarget(el: EventTarget | null): boolean {
  const node = el as HTMLElement | null;
  if (!node) return false;
  if (node.isContentEditable) return true;
  const tag = node.tagName;
  return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT";
}

export function HomePage() {
  const presets = useAppState((s) => s.presets);
  const homePreset = useAppState((s) => s.homePreset);
  const history = useLiveHistory();
  const [quickOpen, setQuickOpen] = useState(false);
  const [quickSeed, setQuickSeed] = useState("");
  const closeQuick = useCallback(() => setQuickOpen(false), []);
  useWindowDrop();

  useEffect(() => {
    const onPaste = (e: ClipboardEvent) => {
      if (quickOpen || hasDialog() || isEditableTarget(e.target) || isEditableTarget(document.activeElement)) return;
      if (e.clipboardData?.files && e.clipboardData.files.length > 0) return;
      const pasted = e.clipboardData?.getData("text/plain") ?? "";
      if (!pasted.trim()) return;
      e.preventDefault();
      setQuickSeed(pasted);
      setQuickOpen(true);
    };
    document.addEventListener("paste", onPaste);
    return () => document.removeEventListener("paste", onPaste);
  }, [quickOpen]);

  const preset = presets.some((p) => p.name === homePreset) ? homePreset : presets[0]!.name;
  return (
    <>
      <div className="home-flow" aria-hidden="true">
        <img src={flowUrl} width={2070} height={365} alt="" draggable={false} />
      </div>
      <Page
        className="home-page"
        innerClassName="home-inner"
        aside={
          <aside className="home-note" aria-label="敏感信息，止于此处。本地处理，守护更安心。">
            <strong className="home-note-title">
              敏感信息，
              <br />
              止于此处。
            </strong>
            <span className="home-note-caption">本地处理，守护更安心。</span>
          </aside>
        }
      >
        <header className="home-brand">
          <img className="home-brand-icon" src={LOGO_URL} width={80} height={80} alt="Tacet 幼苗角色 Logo" />
          <h1>Tacet</h1>
          <p>该静默处，自有分寸</p>
        </header>
        <HomeModelGuide />
        <DropZone compact={history.length > 0} preset={preset} />
        <div className="home-quick-bar">
          <button
            type="button"
            className="home-quick-btn"
            aria-label="粘贴文本快速脱敏 · ⌘V"
            onClick={() => {
              setQuickSeed("");
              setQuickOpen(true);
            }}
          >
            <Icon name="copy" size={14} />
            <span>粘贴文本快速脱敏</span>
            <kbd>⌘V</kbd>
          </button>
        </div>
        {history.length > 0 && (
          <section aria-labelledby="recentTitle">
            <div className="recent-head">
              <h2 id="recentTitle">最近</h2>
              <button type="button" className="history-all" onClick={() => openModal({ type: "recent" })}>
                查看全部 <Icon name="chev-r" size={16} />
              </button>
            </div>
            <div className="list home-history">
              <HistoryRows entries={history.slice(0, 3)} />
            </div>
          </section>
        )}
      </Page>
      <QuickTextModal open={quickOpen} initialText={quickSeed} initialPreset={preset} onClose={closeQuick} />
    </>
  );
}
