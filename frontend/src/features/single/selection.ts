import { findManualOccurrences } from "../../domain/single";
import { openPop } from "../../overlay/store";
import { getState } from "../../store";

/** Resolve the enclosing `.tx` plain-text run span for a range boundary node (works through `<mark class="find-hl">`). */
function enclosingTextRun(node: Node): HTMLElement | null {
  const el = node.nodeType === 3 ? node.parentElement : (node as Element | null);
  return el?.closest<HTMLElement>(".tx") ?? null;
}

/** UTF-16 character offset of `(container, offset)` relative to the full text of `span`. */
function offsetInSpan(span: HTMLElement, container: Node, offset: number): number | null {
  if (container.nodeType === 3) {
    const walker = document.createTreeWalker(span, NodeFilter.SHOW_TEXT);
    let total = 0;
    for (let cur = walker.nextNode(); cur; cur = walker.nextNode()) {
      if (cur === container) return total + offset;
      total += (cur as Text).data.length;
    }
    return null;
  }
  if (container === span || span.contains(container)) {
    const prefix = document.createRange();
    prefix.selectNodeContents(span);
    prefix.setEnd(container, offset);
    return prefix.toString().length;
  }
  return null;
}

/** After the mouse is released inside the document: if plain text of one text run is selected, offer to redact it. */
export function setSelectionPopover(): void {
  const sel = window.getSelection();
  const single = getState().single;
  if (!sel || sel.isCollapsed || !single || single.live?.closed) return;
  const r = sel.getRangeAt(0);
  const startSpan = enclosingTextRun(r.startContainer);
  const endSpan = enclosingTextRun(r.endContainer);
  if (!startSpan || startSpan !== endSpan || !startSpan.dataset.k) return;
  const start = offsetInSpan(startSpan, r.startContainer, r.startOffset);
  const end = offsetInSpan(startSpan, r.endContainer, r.endOffset);
  if (start == null || end == null) return;
  const st = Math.min(start, end);
  const en = Math.max(start, end);
  const k = startSpan.dataset.k;
  const [pi, bi, si] = k.split(".").map(Number) as [number, number, number];
  const seg = single.pages[pi]?.[bi]?.segs?.[si];
  if (!seg || seg.h != null) return;
  const text = (startSpan.textContent ?? "").slice(st, en);
  if (!text.trim() || seg.t.slice(st, en) !== text) return;
  const count = findManualOccurrences(single, { k, st, en, text }).length;
  openPop(r.getBoundingClientRect(), { kind: "selection", selection: { k, st, en, text, count } }, { focus: false });
}
