import { expect, it } from "vitest";
import { intervalsStartedBy } from "./intervals";

// The desktop runtime is imported while the setup files load (setup.ts reaches it through the services).
// Verify that mygo-runtime starts no background intervals on import, and that the interval guard in
// intervals.ts is installed and captures callers (#16).
it("mygo-runtime starts no background intervals on import", () => {
  expect(intervalsStartedBy("mygo-runtime")).toBe(0);
});

it("the interval guard intercepts window.setInterval so timers are cleared when a test file ends", () => {
  const before = intervalsStartedBy("intervals.test.ts");
  const id = window.setInterval(() => {}, 60_000);
  try {
    expect(intervalsStartedBy("intervals.test.ts")).toBe(before + 1);
  } finally {
    window.clearInterval(id);
  }
});
