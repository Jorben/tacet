import { findManualOccurrences } from "../../domain/single";
import { openPop } from "../../overlay/store";
import { getState } from "../../store";

/** After the mouse is released inside the document: if plain text of one text run is selected, offer to redact it. */
export function setSelectionPopover(): void {
  const sel = window.getSelection();
  const single = getState().single;
  if (!sel || sel.isCollapsed || !single || single.live?.closed) return;
  const r = sel.getRangeAt(0);
  const a = r.startContainer;
  const b = r.endContainer;
  if (a !== b || a.nodeType !== 3) return;
  const span = a.parentElement;
  if (!span || !span.classList.contains("tx")) return;
  const st = Math.min(r.startOffset, r.endOffset);
  const en = Math.max(r.startOffset, r.endOffset);
  const text = (a as Text).data.slice(st, en);
  if (!text.trim()) return;
  const k = span.dataset.k!;
  const count = findManualOccurrences(single, { k, st, en, text }).length;
  openPop(r.getBoundingClientRect(), { kind: "selection", selection: { k, st, en, text, count } }, { focus: false });
}
