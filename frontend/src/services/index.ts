import { isMyGo } from "mygo-runtime";
import { mockService } from "./mock";
import { mygoService } from "./mygo";
import type { TacetService } from "./types";

export type { AppInfo, HostKind, TacetService } from "./types";

let current: TacetService | null = null;

/** A real MyGo desktop host injects window.mygo; a plain browser (dev, tests, walkthrough) does not. */
export function inDesktopHost(): boolean {
  return isMyGo();
}

export function getService(): TacetService {
  if (!current) current = typeof window !== "undefined" && inDesktopHost() ? mygoService : mockService;
  return current;
}

export function setService(s: TacetService | null) {
  current = s;
}
