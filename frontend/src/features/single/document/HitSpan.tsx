import { memo } from "react";
import { clickHit } from "../../../actions/single";
import { categoryPlaceholder } from "../../../domain/categories";
import { useAppState } from "../../../store";
import type { Hit, Treatment } from "../../../domain/types";
import { categoryColor } from "../../../ui";
import { useTwin } from "./twin";
import { useDocSearch } from "./searchContext";

interface HitSpanProps {
  hit: Hit;
  treatment: Treatment;
  focused: boolean;
  /** Show the result of the decision (blocked-out or placeholder) instead of the original text. */
  revealed: boolean;
  /** Part of the effect column of the compare view. */
  effectColumn: boolean;
  /** Only one of the two copies of a hit may carry the DOM id. */
  withId: boolean;
}

/** A detected piece of text inside the document. Clicking opens its popover. */
export const HitSpan = memo(function HitSpan({ hit, treatment, focused, revealed, effectColumn, withId }: HitSpanProps) {
  const twin = useTwin(hit.id);
  const { query, activeMatch } = useDocSearch();
  const placeholder = treatment === "ph";
  // the placeholder exactly as the output writes it
  const ph = categoryPlaceholder(useAppState((s) => s.categories), hit.type);
  const text = revealed && hit.state === "redact" && placeholder ? ph : hit.text;
  const isSearchMatch = !!query && hit.text.toLowerCase().includes(query);
  const isSearchCur = isSearchMatch && activeMatch?.kind === "hit" && activeMatch.hitId === hit.id;
  const cls = [
    "hit",
    hit.state === "keep" && "keep",
    hit.low && !hit.seen && hit.state === "redact" && "low",
    placeholder && "ph",
    focused && "focus",
    twin && "twin",
    isSearchMatch && "find-match",
    isSearchCur && "find-cur",
  ]
    .filter(Boolean)
    .join(" ");
  return (
    <span
      className={cls}
      style={categoryColor(hit.type)}
      data-hit={hit.id}
      data-find-cur={isSearchCur && withId ? "1" : undefined}
      id={withId ? "h" + hit.id : undefined}
      onClick={(e) => {
        e.stopPropagation();
        clickHit(hit.id, effectColumn);
      }}
    >
      {text}
    </span>
  );
});
