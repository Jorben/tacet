import { createContext, useContext } from "react";
import type { DocSearchMatch } from "../../../domain/single";

export interface DocSearchContextValue {
  /** Lowercased trimmed query; empty string when search is inactive. */
  query: string;
  matches: DocSearchMatch[];
  activeMatch: DocSearchMatch | null;
}

const EMPTY: DocSearchContextValue = { query: "", matches: [], activeMatch: null };

export const DocSearchContext = createContext<DocSearchContextValue>(EMPTY);

export const useDocSearch = (): DocSearchContextValue => useContext(DocSearchContext);
