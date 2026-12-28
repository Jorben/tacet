// Immediate granular decision command stream to the kernel, serialized per file.
// Every user choice or undo goes straight through here instead of being hoarded in the UI until leave/quit.
// A failed write keeps its merged per-finding delta until a later write succeeds, is resent, or the file is dropped.
// Refusals with DECISIONS_CLOSED are kept separately so they never block unrelated actions, yet reopen automatically
// if a failed publish returns the file to a writable state.
import { getService } from "../services";
import type { EngineUndoResult } from "../services/types";

export type Decisions = { id: number; keep: boolean }[];

/** Choices of one file that the kernel refused, merged per finding so a retry lands all of them. */
export interface UnsavedDecisions { job: string; ds: Decisions; failure: unknown }

/** True when the kernel refused because the file's document is going or has gone out. */
export const isTooLateError = (err: unknown): boolean =>
  String((err as { message?: string })?.message ?? err).includes("DECISIONS_CLOSED");

const tooLate = (u: UnsavedDecisions): boolean => isTooLateError(u.failure);

/** What a refusal as too late becomes when the file came back: `errorText` has the sentence. */
const REOPENED = "DECISIONS_REOPENED";

/** Per-file serialized tail of in-flight writes and undos. */
const pending = new Map<string, Promise<void>>();
const unsaved = new Map<string, UnsavedDecisions>();

/** Refused writes that can still land: what blocks export/retry/quit and scopes “停止并清理”. */
const landable = (): UnsavedDecisions[] => [...unsaved.values()].filter((u) => !tooLate(u));

let refused: readonly string[] = [];
const refusedListeners = new Set<() => void>();
function refusedChanged(): void {
  refused = landable().map((u) => u.job);
  refusedListeners.forEach((l) => l());
}
export const refusedJobs = (): readonly string[] => refused;
export function onRefusedChange(listener: () => void): () => void {
  refusedListeners.add(listener);
  return () => refusedListeners.delete(listener);
}

function mergeDeltas(prev: Decisions | undefined, next: Decisions): Decisions {
  if (!prev?.length) return next;
  const merged = new Map<number, boolean>();
  prev.forEach((d) => merged.set(d.id, d.keep));
  next.forEach((d) => merged.set(d.id, d.keep));
  return [...merged.entries()].map(([id, keep]) => ({ id, keep }));
}

function dispatchWrite(job: string, ds: Decisions): Promise<void> {
  const e = getService().engine!;
  return ds.length === 1 ? e.decideFinding(job, ds[0]!.id, ds[0]!.keep) : e.decide(job, ds);
}

function enqueue<T>(job: string, task: () => Promise<T>): Promise<T> {
  const before = pending.get(job) ?? Promise.resolve();
  const run = before.then(task);
  const tail: Promise<void> = run.then(() => {}, () => {}).then(() => {
    if (pending.get(job) === tail) pending.delete(job);
  });
  pending.set(job, tail);
  return run;
}

/** Queues an immediate granular write behind any in-flight command on this file. */
export function sendDecisions(job: string, ds: Decisions): Promise<void> {
  if (!getService().engine || !ds.length) return pending.get(job) ?? Promise.resolve();
  return enqueue(job, async () => {
    const prev = unsaved.get(job);
    const payload = prev && !tooLate(prev) ? mergeDeltas(prev.ds, ds) : ds;
    try {
      await dispatchWrite(job, payload);
      if (unsaved.delete(job)) refusedChanged();
    } catch (failure) {
      unsaved.set(job, { job, ds: payload, failure });
      refusedChanged();
      throw failure;
    }
  });
}

/** Queues a single-finding decision write. */
export const sendDecision = (job: string, id: number, keep: boolean): Promise<void> =>
  sendDecisions(job, [{ id, keep }]);

/** Queues a kernel-backed undo behind any in-flight write on this file. */
export function sendUndo(job: string): Promise<EngineUndoResult> {
  const e = getService().engine;
  if (!e) return Promise.resolve({ undone: false, remaining: 0 });
  return enqueue(job, async () => {
    const prev = unsaved.get(job);
    if (prev && !tooLate(prev)) {
      try {
        await dispatchWrite(job, prev.ds);
        unsaved.delete(job);
        refusedChanged();
      } catch (failure) {
        unsaved.set(job, { job, ds: prev.ds, failure });
        refusedChanged();
        throw failure;
      }
    }
    return e.undoDecision(job);
  });
}

/** Some command has not been answered yet. */
export const decisionsOnTheirWay = (): boolean => pending.size > 0;

/** Waits until no command on this file is in flight (including ones queued during the wait). */
export async function decisionsSettled(job: string): Promise<void> {
  while (pending.has(job)) await pending.get(job);
}

/** Waits for in-flight commands on this file and retries any landable failure before exporting or confirming it. */
export async function settleJobDecisions(job: string): Promise<void> {
  await decisionsSettled(job);
  const u = unsaved.get(job);
  if (u && !tooLate(u)) await sendDecisions(job, u.ds);
}

/** Unsaved landable choices of one file, if any. */
export const unsavedDecisions = (job: string): Decisions | undefined => {
  const u = unsaved.get(job);
  return u && !tooLate(u) ? u.ds : undefined;
};

/** The kernel's last refusal of a file, of whatever kind. */
export const refusalOf = (job: string): unknown => unsaved.get(job)?.failure;

/** Files whose last write was refused as too late. */
export const tooLateJobs = (): string[] => [...unsaved.values()].filter(tooLate).map((u) => u.job);

/** A publish gave up on this file: choices refused as too late are retryable again so the next export follows them. */
export function reopenDecisions(job: string): void {
  const u = unsaved.get(job);
  if (!u || !tooLate(u)) return;
  unsaved.set(job, { ...u, failure: new Error(REOPENED) });
  refusedChanged();
}

/** Waits until no command is in flight anywhere, returning all landable refused writes. */
export async function allDecisionsSettled(): Promise<UnsavedDecisions[]> {
  while (pending.size) await Promise.all(pending.values());
  return landable();
}

/** Resends refused choices for these files; skips any file with a newer command already in flight. */
export function resendDecisions(jobs: string[]): void {
  for (const job of jobs) {
    if (pending.has(job)) continue;
    const u = unsaved.get(job);
    if (u && !tooLate(u)) void sendDecisions(job, u.ds).catch(() => {});
  }
}

/** Retries a file's refused choices only when no newer command is already in flight on it. */
export function retryUnsavedIfIdle(job: string): Promise<void> | null {
  if (pending.has(job)) return null;
  const u = unsaved.get(job);
  if (!u || tooLate(u)) return null;
  return sendDecisions(job, u.ds);
}

/** The file will not be exported, so any refused choices on it no longer stand in the way. */
export async function forgetDecisions(job: string): Promise<void> {
  await decisionsSettled(job);
  if (unsaved.delete(job)) refusedChanged();
}

/** Fresh start for tests. */
export function resetDecisions(): void {
  pending.clear();
  unsaved.clear();
  refusedChanged();
}
