import { afterAll } from "vitest";

// Any window.setInterval started during module evaluation or tests must be cleared before jsdom is torn down,
// otherwise a lingering timer fires after teardown ("window is not defined", #16).
//
// This is its own setup file, listed first in vitest.config.ts and importing nothing that reaches app or runtime
// modules: ES module imports evaluate before a file's body, so installing the guard here ensures it is active
// before setup.ts imports the services and desktop runtime.
const started = new Map<number, string>(); // id -> stack of the call that started it
const realSetInterval = window.setInterval.bind(window);
window.setInterval = ((...args: Parameters<typeof window.setInterval>) => {
  const id = realSetInterval(...args);
  started.set(id, new Error().stack ?? "");
  return id;
}) as typeof window.setInterval;
afterAll(() => {
  started.forEach((_, id) => window.clearInterval(id));
  started.clear();
});

/** How many of the intervals to be cleared when this file ends were started from code whose path contains from. */
export function intervalsStartedBy(from: string): number {
  let n = 0;
  started.forEach((stack) => {
    if (stack.includes(from)) n++;
  });
  return n;
}
