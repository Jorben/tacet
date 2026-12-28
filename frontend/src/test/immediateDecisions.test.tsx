// P0 immediate granular decision command stream + kernel-backed undo + mock isolation tests.
import { afterEach, beforeAll, beforeEach, describe, expect, it } from "vitest";
import { act, waitFor } from "@testing-library/react";
import { openBatchFile, setBatchMode, startBatch } from "../actions/batch";
import { confirmLiveBatchFile, startLive, takePaths } from "../actions/live";
import { focusHit, openCategoryMenu, setHitState, setSameAll, undoSingle } from "../actions/single";
import { closeModal, closePop, dismissToast, overlayStore } from "../overlay/store";
import { setService } from "../services";
import { createMockService, MockDecisionLedger } from "../services/mock";
import { getState, resetStore } from "../store";
import { FakeEngine, unit } from "./liveFake";
import { mountApp, pick } from "./helpers";

beforeAll(mountApp);

let fake: FakeEngine;
let stop: () => void;

beforeEach(() => {
  act(() => { resetStore(); closeModal(); closePop(); dismissToast(); });
  fake = new FakeEngine();
  setService(createMockService({ engine: fake }));
  stop = startLive();
});
afterEach(() => {
  stop();
  setService(null);
});

const single = () => getState().single!;
const batch = () => getState().batch!;
const toastText = () => overlayStore.get().toast?.msg ?? "";
const gate = () => { let open = () => {}; const p = new Promise<void>((r) => { open = r; }); return [p, open] as const; };

async function openMultiHitSingle() {
  fake.units = [unit(1, "电话 13812345678 备用 13812345678 邮箱 a@b.co", [
    { id: 11, start: 3, end: 14, category: "phone" },
    { id: 12, start: 18, end: 29, category: "phone" },
    { id: 13, start: 33, end: 39, category: "email" },
  ])];
  fake.rows = [fake.row(0, "awaiting_review", { pending: 1 })];
  takePaths(["/d/multi.txt"]);
  await waitFor(() => expect(single()?.phase).toBe("review"));
}

async function openMultiHitBatchFile() {
  fake.units = [unit(1, "电话 13812345678 备用 13900001111 邮箱 a@b.co", [
    { id: 31, start: 3, end: 14, category: "phone" },
    { id: 32, start: 18, end: 29, category: "phone" },
    { id: 33, start: 33, end: 39, category: "email" },
  ])];
  fake.rows = [fake.row(0, "preflighted"), fake.row(1, "preflighted")];
  takePaths(["/d/a.txt", "/d/b.txt"]);
  await waitFor(() => expect(batch()?.live?.id).toBe("b0001"));
  startBatch();
  await waitFor(() => expect(batch().phase).toBe("run"));
  fake.rows = [fake.row(0, "awaiting_review", { pending: 1 }), fake.row(1, "completed")];
  await act(() => fake.emitBatch());
  act(() => openBatchFile(0));
  await waitFor(() => expect(single()?.from).toBe("batch"));
}

describe("P0 即时细粒度决策流（无本地囤积）", () => {
  it("单文件点击单条命中：立刻只发送该条（decideFinding），不发送整份文档", async () => {
    await openMultiHitSingle();
    const singleCalls: [string, number, boolean][] = [];
    const orig = fake.decideFinding.bind(fake);
    fake.decideFinding = async (job, id, keep) => { singleCalls.push([job, id, keep]); return orig(job, id, keep); };

    act(() => { setSameAll(false); focusHit(0); setHitState("keep"); });
    await waitFor(() => expect(singleCalls).toEqual([["j1", 11, true]]));
    expect(fake.decisionLog).toEqual([{ job: "j1", ds: [{ id: 11, keep: true }] }]);
    expect(fake.decisionsHeld("j1")).toEqual({ 11: true });
  });

  it("批次文件点击单条命中：不用离开文件就立刻写入内核，只发改动项", async () => {
    await openMultiHitBatchFile();
    act(() => { focusHit(2); setHitState("keep"); });
    await waitFor(() => expect(fake.decisionLog).toEqual([{ job: "j1", ds: [{ id: 33, keep: true }] }]));
    expect(fake.decisionsHeld("j1")).toEqual({ 33: true });
  });

  it("同值全部（sameAll）与按类别全部保留：立刻只发送受影响的 delta，不发送无关命中", async () => {
    await openMultiHitSingle();
    act(() => { setSameAll(true); focusHit(0); setHitState("keep"); });
    await waitFor(() => expect(fake.decisionLog).toHaveLength(1));
    expect(fake.decisionLog[0]).toEqual({ job: "j1", ds: [{ id: 11, keep: true }, { id: 12, keep: true }] });
    expect(fake.decisionsHeld("j1")).toEqual({ 11: true, 12: true });

    // Category keepAll on email sends only id 13
    act(() => openCategoryMenu(document.body, "email"));
    pick("全部保留");
    await waitFor(() => expect(fake.decisionLog).toHaveLength(2));
    expect(fake.decisionLog[1]).toEqual({ job: "j1", ds: [{ id: 13, keep: true }] });
  });

  it("内核驱动撤销（UndoDecision）：单条与多条动作均可按内核历史逐步回退，拒绝时保留撤销栈", async () => {
    await openMultiHitSingle();
    act(() => { setSameAll(false); focusHit(0); setHitState("keep"); });
    await waitFor(() => expect(fake.decisionsHeld("j1")).toEqual({ 11: true }));

    act(() => { setSameAll(true); focusHit(0); setHitState("redact"); });
    await waitFor(() => expect(fake.decisionsHeld("j1")).toEqual({ 11: false, 12: false }));

    // Refused undo preserves UI state and undo stack
    fake.undoFails = new Error("STORE_FAILED");
    act(() => undoSingle());
    await waitFor(() => expect(fake.calls).toContain("undo:j1"));
    await waitFor(() => expect(toastText()).toContain("STORE_FAILED"));
    expect(getState().undo).toHaveLength(2);
    expect(single().hits[0]!.state).toBe("redact");

    // First accepted undo reverts the grouped sameAll action: hit 0 returns to keep, hit 1 returns to default redact
    fake.undoFails = null;
    act(() => undoSingle());
    await waitFor(() => expect(single().hits[0]!.state).toBe("keep"));
    expect(single().hits[1]!.state).toBe("redact");
    expect(fake.decisionsHeld("j1")).toEqual({ 11: true });
    expect(getState().undo).toHaveLength(1);

    // Second undo reverts the initial keep: hit 0 returns to redact
    act(() => undoSingle());
    await waitFor(() => expect(single().hits[0]!.state).toBe("redact"));
    expect(fake.decisionsHeld("j1")).toEqual({});
    expect(getState().undo).toEqual([]);
  });

  it("在途写入与随后的撤销按文件串行：撤销排在写入之后执行", async () => {
    await openMultiHitSingle();
    const [held, release] = gate();
    fake.decideGateOf.set("j1", held);
    act(() => { focusHit(0); setHitState("keep"); });
    act(() => undoSingle());
    await new Promise((r) => setTimeout(r, 15));
    expect(fake.calls.filter((c) => c === "undo:j1")).toEqual([]);
    release();
    await waitFor(() => expect(single().hits[0]!.state).toBe("redact"));
    const seq = fake.calls.filter((c) => c === "decide" || c === "undo:j1");
    expect(seq).toEqual(["decide", "undo:j1"]);
    expect(fake.decisionsHeld("j1")).toEqual({});
  });

  it("前一次点击写入失败后，下一次点击合并失败 delta 一并落盘", async () => {
    await openMultiHitSingle();
    fake.decideFails = new Error("STORE_FAILED");
    act(() => { setSameAll(false); focusHit(0); setHitState("keep"); });
    await waitFor(() => expect(toastText()).toContain("未能保存"));
    expect(fake.decisionsHeld("j1")).toEqual({});

    fake.decideFails = null;
    act(() => { focusHit(2); setHitState("keep"); });
    await waitFor(() => expect(fake.decisionsHeld("j1")).toEqual({ 11: true, 13: true }));
  });

  it("文件已在内核进入发布而界面尚未收到事件：点击时立刻收到 DECISIONS_CLOSED 并转只读", async () => {
    await openMultiHitBatchFile();
    fake.rows = [fake.row(0, "publishing"), fake.row(1, "completed")];
    act(() => { focusHit(0); setHitState("keep"); });
    await waitFor(() => expect(single().live!.closed).toBe(true));
    expect(toastText()).toContain("不会进入导出文件");
    expect(fake.decisionsHeld("j1")).toEqual({});
  });

  it("严格方式点击选择后在写入在途时立刻确认导出：等待该写入落地后确认，不重复发送决定", async () => {
    fake.units = [unit(1, "电话 13812345678", [{ id: 31, start: 3, end: 14, category: "phone" }])];
    fake.rows = [fake.row(0, "preflighted"), fake.row(1, "preflighted")];
    takePaths(["/d/a.txt", "/d/b.txt"]);
    await waitFor(() => expect(batch()?.live?.id).toBe("b0001"));
    setBatchMode("strict");
    startBatch();
    await waitFor(() => expect(batch().phase).toBe("run"));
    fake.rows = [fake.row(0, "awaiting_review", { pending: 1, confirm: true }), fake.row(1, "completed")];
    await act(() => fake.emitBatch());
    act(() => openBatchFile(0));
    await waitFor(() => expect(single()?.from).toBe("batch"));

    const [held, release] = gate();
    fake.decideGateOf.set("j1", held);
    act(() => { focusHit(0); setHitState("keep"); });
    const confirming = confirmLiveBatchFile();
    await new Promise((r) => setTimeout(r, 15));
    expect(fake.confirmed).toEqual([]);
    release();
    await act(() => confirming);
    expect(fake.confirmed).toEqual(["j1"]);
    expect(fake.decisionLog).toEqual([{ job: "j1", ds: [{ id: 31, keep: true }] }]);
  });

  it("MockDecisionLedger 独立提供内核一致的记录、回退与 DECISIONS_CLOSED 规则", () => {
    const ledger = new MockDecisionLedger();
    ledger.record("j1", [{ id: 1, keep: true }]);
    ledger.record("j1", [{ id: 1, keep: false }, { id: 2, keep: true }]);
    expect(ledger.undo("j1")).toEqual({
      undone: true,
      remaining: 1,
      findings: [{ id: 1, decision: "keep" }, { id: 2, decision: "" }],
    });
    ledger.setClosed("j1", true);
    expect(() => ledger.record("j1", [{ id: 1, keep: false }])).toThrow("DECISIONS_CLOSED");
    expect(() => ledger.undo("j1")).toThrow("DECISIONS_CLOSED");
  });
});
