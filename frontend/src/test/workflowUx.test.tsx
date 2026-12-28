// Wave 2 Workflow & Review Efficiency UX tests:
// 1. Active Task Center (Rail badge + TaskDrawer)
// 2. Single-file By-Term aggregation, cycling, 1-click bulk toggle, live writes/undo & read-only guard
// 3. Manual selection same-document propagation (demo + live + undo + read-only guard)
// 4. In-document search (⌘F / Ctrl+F / icon, highlighting, navigation, Esc, shortcut non-interference)
// 5. Virtualized FilesTab (5,000+ rows bounded DOM, scroll windowing, filtering, search, keyboard open)
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, waitFor } from "@testing-library/react";
import { startLive, takePaths } from "../actions/live";
import { addManualRedaction, setTermHitsState, undoSingle } from "../actions/single";
import { createBatch } from "../domain/batch";
import { findManualOccurrences, termGroups } from "../domain/single";
import { closeModal, closePop, dismissToast, overlayStore } from "../overlay/store";
import { setService } from "../services";
import { createMockService } from "../services/mock";
import { getState, resetStore, store } from "../store";
import { activeTasks, archivedHistory } from "../store/selectors";
import { FakeEngine, unit } from "./liveFake";
import { $, $$, click, go, key, mountApp, press, tick, type as typeInto } from "./helpers";

beforeAll(mountApp);

describe("Wave 2 · 活跃任务中心 (Rail + TaskDrawer)", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("Rail 任务按钮显示活跃/待处理任务计数徽标，并将活跃任务与已归档历史清晰分离", () => {
    go("home");
    // demoHistory has 2 done (archived) + 1 keep (active/pending)
    const active = activeTasks(getState());
    const archived = archivedHistory(getState());
    expect(active).toHaveLength(1);
    expect(archived).toHaveLength(2);
    expect($(".rail-badge")!.textContent).toBe("1");
    // Rail buttons list stays strictly 4 navigation buttons
    expect($$("#rail button").map((b) => b.getAttribute("aria-label"))).toEqual(["任务", "方案", "插件", "设置"]);

    // Click “任务” while on home toggles TaskDrawer
    press("任务", "#rail");
    const drawer = $("#taskDrawer")!;
    expect(drawer).toBeTruthy();
    expect($('[data-section="active"]', drawer)!.textContent).toContain("供应商合同");
    expect($('[data-section="active"]', drawer)!.textContent).not.toContain("季度客户材料");
    expect($('[data-section="archived"]', drawer)!.textContent).toContain("季度客户材料");
    expect($('[data-section="archived"]', drawer)!.textContent).toContain("述职报告.docx");

    // Escape closes TaskDrawer
    key("Escape");
    expect($("#taskDrawer")).toBeNull();
  });

  it("无活跃任务时不显示计数徽标；在单文件/批次复核页打开 TaskDrawer 可一键返回首页或切换任务", () => {
    go("blank");
    expect($(".rail-badge")).toBeNull();
    press("任务", "#rail");
    expect($("#taskDrawer")!.textContent).toContain("当前没有进行中或待处理任务");
    // Clicking outside closes drawer
    act(() => {
      document.body.dispatchEvent(new MouseEvent("mousedown", { bubbles: true }));
    });
    expect($("#taskDrawer")).toBeNull();

    // Open a single review + a running batch simultaneously
    go("s2");
    act(() => {
      const b = createBatch(["甲.pdf", "乙.pdf"], { title: "法务批次", preset: "办公外发", modelId: null });
      b.phase = "run";
      store.update((d) => { d.batch = b; });
    });
    expect($(".rail-badge")!.textContent).toBe("3"); // batch + single + demo-3 keep
    press("任务", "#rail");
    expect($("#taskDrawer")!.textContent).toContain("法务批次");
    expect($("#taskDrawer")!.textContent).toContain("劳动合同.pdf");
    // 1-click switch to the batch
    click($$("#taskDrawer .td-row").find((r) => r.textContent!.includes("法务批次"))!);
    expect(getState().view).toBe("batch");
    expect($("#taskDrawer")).toBeNull();

    // Open TaskDrawer from batch and return home
    press("任务", "#rail");
    press("返回首页 / 新建任务", "#taskDrawer");
    expect(getState().view).toBe("home");
  });

  it("真实引擎：暂存的后台任务显示在任务中心并支持一键切换恢复，密码锁定任务标示“需要密码”", async () => {
    vi.useRealTimers();
    act(() => { resetStore(); closeModal(); closePop(); dismissToast(); });
    const fake = new FakeEngine();
    setService(createMockService({ engine: fake }));
    const stop = startLive();
    try {
      fake.units = [unit(1, "电话 13812345678", [{ id: 11, start: 3, end: 14, category: "phone" }])];
      takePaths(["/d/first.txt"]);
      await waitFor(() => expect(fake.calls).toContain("start"));
      await fake.emit("awaiting_review", { pending: 1 });
      await waitFor(() => expect(getState().single?.phase).toBe("review"));

      // Second file shelves the first one; second file is locked awaiting password
      takePaths(["/d/locked.pdf"]);
      await waitFor(() => expect(getState().single?.name).toBe("locked.pdf"));
      await fake.emit("locked", { detail: "password_required" });
      await waitFor(() => expect(getState().single?.live?.locked).toBe(true));
      act(() => closeModal());

      expect($(".rail-badge")!.textContent).toBe("2");
      press("任务", "#rail");
      const activeSec = $('#taskDrawer [data-section="active"]')!;
      expect(activeSec.textContent).toContain("locked.pdf");
      expect(activeSec.textContent).toContain("需要密码");
      expect(activeSec.textContent).toContain("first.txt");
      expect(activeSec.textContent).toContain("后台 / 已暂存");

      // 1-click switch directly back to shelved first.txt (no extra resume modal)
      click($$("#taskDrawer .td-row").find((r) => r.textContent!.includes("first.txt"))!);
      await waitFor(() => expect(getState().single?.name).toBe("first.txt"));
      expect(overlayStore.get().modal).toBeNull();
    } finally {
      stop();
      setService(null);
    }
  });
});

describe("Wave 2 · 单文件按具体词聚合、循环定位与一键批量切换", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("按具体词分组归一化 (type, text)、展示 ×N 频次、点击循环跳转并一键全部保留/涂抹 + 撤销", () => {
    go("s2");
    // Inject a whitespace variant of an existing repeated term to test normalization
    const sample = getState().single!;
    const groupsBefore = termGroups(sample);
    const repeated = groupsBefore.find((g) => g.hitIds.length > 1)!;
    expect(repeated).toBeTruthy();

    // Switch sidebar to “按具体词”
    press("按具体词", "#cats");
    expect($('.term-list[data-mode="term"]')).toBeTruthy();
    const row = $$(".term-row").find((r) => r.querySelector(".term-text")?.textContent === repeated.text)!;
    expect(row).toBeTruthy();
    expect(row.querySelector(".term-count")!.textContent).toBe(`×${repeated.hitIds.length}`);

    // Clicking term main cycles through occurrences
    const mainBtn = row.querySelector<HTMLButtonElement>(".term-main")!;
    click(mainBtn);
    expect(getState().single!.focus).toBe(repeated.hitIds[0]);
    click(mainBtn);
    expect(getState().single!.focus).toBe(repeated.hitIds[1]);

    // 1-click “全部保留” updates all occurrences
    const actBtn = row.querySelector<HTMLButtonElement>(".term-act")!;
    expect(actBtn.textContent).toBe("全部保留");
    click(actBtn);
    for (const id of repeated.hitIds) {
      expect(getState().single!.hits[id]!.state).toBe("keep");
    }
    expect(row.querySelector<HTMLButtonElement>(".term-act")!.textContent).toBe("全部涂抹");

    // 1-click “全部涂抹” re-redacts all occurrences
    click(row.querySelector<HTMLButtonElement>(".term-act")!);
    for (const id of repeated.hitIds) {
      expect(getState().single!.hits[id]!.state).toBe("redact");
    }

    // Undo restores previous state (all kept)
    press("撤销");
    for (const id of repeated.hitIds) {
      expect(getState().single!.hits[id]!.state).toBe("keep");
    }
  });

  it("真实引擎：按具体词一键批量切换立即写入内核并支持内核撤销，只读态下完全禁用拦截", async () => {
    vi.useRealTimers();
    act(() => { resetStore(); closeModal(); closePop(); dismissToast(); });
    const fake = new FakeEngine();
    setService(createMockService({ engine: fake }));
    const stop = startLive();
    try {
      fake.units = [unit(1, "甲方 张三 乙方  张三  联系 a@b.co", [
        { id: 101, start: 3, end: 5, category: "person" },
        { id: 102, start: 9, end: 13, category: "person" }, // " 张三 " -> normalizes to "张三"
        { id: 103, start: 17, end: 23, category: "email" },
      ])];
      fake.rows = [fake.row(0, "awaiting_review", { pending: 1 })];
      takePaths(["/d/terms.txt"]);
      await waitFor(() => expect(getState().single?.phase).toBe("review"));

      press("按具体词", "#cats");
      const row = $$(".term-row").find((r) => r.querySelector(".term-text")?.textContent === "张三")!;
      expect(row).toBeTruthy();
      expect(row.querySelector(".term-count")!.textContent).toBe("×2");

      // Bulk keep immediately writes both finding IDs to kernel
      click(row.querySelector<HTMLButtonElement>(".term-act")!);
      await waitFor(() => expect(fake.decisionsHeld("j1")).toEqual({ 101: true, 102: true }));

      // Kernel undo reverts both findings
      act(() => undoSingle());
      await waitFor(() => expect(getState().single!.hits[0]!.state).toBe("redact"));
      expect(getState().single!.hits[1]!.state).toBe("redact");
      expect(fake.decisionsHeld("j1")).toEqual({});

      // Read-only guard: when live.closed is true, toggle button is disabled and direct action is blocked
      act(() => store.update((d) => { d.single!.live!.closed = true; }));
      const disabledBtn = $$(".term-row").find((r) => r.querySelector(".term-text")?.textContent === "张三")!.querySelector<HTMLButtonElement>(".term-act")!;
      expect(disabledBtn.disabled).toBe(true);
      act(() => setTermHitsState([0, 1], "keep"));
      expect(getState().single!.hits[0]!.state).toBe("redact");
      expect(fake.decisionsHeld("j1")).toEqual({});
    } finally {
      stop();
      setService(null);
    }
  });
});

describe("Wave 2 · 手动框选同文档多处传播 (仅此处 / 全文共 N 处全部涂抹)", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  function selectTextInRun(needle: string) {
    const run = $$("#docScroll .tx").find((e) => e.textContent!.includes(needle))!;
    expect(run).toBeTruthy();
    const idx = run.textContent!.indexOf(needle);
    const range = document.createRange();
    range.setStart(run.firstChild!, idx);
    range.setEnd(run.firstChild!, idx + needle.length);
    range.getBoundingClientRect = () => new DOMRect(20, 20, 48, 16);
    const sel = window.getSelection()!;
    sel.removeAllRanges();
    sel.addRange(range);
    act(() => { $("#docScroll")!.dispatchEvent(new MouseEvent("mouseup", { bubbles: true })); });
  }

  it("选中全文出现多次的文本时显示“仅此处 / 全文共 N 处全部涂抹”，可一键全涂并一次撤销", () => {
    go("s2");
    // Ensure a distinct token appears 3 times across paragraphs
    act(() => {
      store.update((d) => {
        const p0 = d.single!.pages[0]!;
        p0.push({ k: "p", segs: [{ t: "内部代号：PHOENIX-99 与 PHOENIX-99" }], at: { page: 0, para: 90, sec: "" } });
        p0.push({ k: "p", segs: [{ t: "再次确认 PHOENIX-99 已归档" }], at: { page: 0, para: 91, sec: "" } });
      });
    });

    const n0 = getState().single!.hits.length;
    selectTextInRun("PHOENIX-99");
    expect($("#layer .sel-scope")!.textContent).toContain("仅此处");
    expect($("#layer .sel-scope")!.textContent).toContain("全文共 3 处全部涂抹");

    // Pick “全文共 3 处全部涂抹” then category “电话”
    press("全文共 3 处全部涂抹", "#layer .sel-scope");
    press("电话", "#layer .typegrid");

    expect(getState().single!.hits).toHaveLength(n0 + 3);
    expect(getState().single!.hits.slice(n0).every((h) => h.manual && h.text === "PHOENIX-99")).toBe(true);
    expect($(".toast")!.textContent).toContain("已涂抹 3 处");

    // Single undo removes all 3 added manual hits
    press("撤销", ".toast");
    expect(getState().single!.hits).toHaveLength(n0);

    // Selecting default “仅此处” redacts only the 1 selected occurrence
    selectTextInRun("PHOENIX-99");
    expect($("#layer .sel-scope")!.textContent).toContain("全文共 3 处全部涂抹");
    press("电话", "#layer .typegrid");
    expect(getState().single!.hits).toHaveLength(n0 + 1);
  });

  it("回归：⌘F 高亮拆分 .tx 节点后，选中高亮之后或高亮内部的文字仍使用相对整段的精确偏移量", () => {
    go("s2");
    act(() => {
      store.update((d) => {
        d.single!.pages[0]!.push({
          k: "p",
          segs: [{ t: "甲方星河科技，乙方客户王某留档" }],
          at: { page: 0, para: 93, sec: "" },
        });
      });
    });

    // Activate ⌘F search for “星河” so the .tx span is split into: "甲方", <mark>星河</mark>, "科技，乙方客户王某留档"
    key("f", { metaKey: true });
    typeInto(".doc-find input", "星河");
    const txSpan = $$("#docScroll .tx").find((e) => e.textContent === "甲方星河科技，乙方客户王某留档")!;
    expect(txSpan).toBeTruthy();
    expect(txSpan.querySelector("mark.find-hl")?.textContent).toBe("星河");

    // 1. Select “王某” in the trailing text node AFTER <mark>
    const trailingNode = txSpan.lastChild as Text;
    expect(trailingNode.nodeType).toBe(3);
    const tailIdx = trailingNode.data.indexOf("王某");
    expect(tailIdx).toBeGreaterThan(0);
    const r1 = document.createRange();
    r1.setStart(trailingNode, tailIdx);
    r1.setEnd(trailingNode, tailIdx + 2);
    r1.getBoundingClientRect = () => new DOMRect(20, 20, 40, 16);
    const sel = window.getSelection()!;
    sel.removeAllRanges();
    sel.addRange(r1);
    act(() => { $("#docScroll")!.dispatchEvent(new MouseEvent("mouseup", { bubbles: true })); });
    expect($("#layer .typegrid")).toBeTruthy();
    press("人名", "#layer .typegrid");

    const addedHit = getState().single!.hits.at(-1)!;
    expect(addedHit.text).toBe("王某");
    // Verify the surrounding paragraph text is intact and NOT corrupted at offset 7..9 of the start of the string
    const block = getState().single!.pages[0]!.at(-1)!;
    const reconstructed = (block.segs ?? []).map((g) => (g.h != null ? `[${getState().single!.hits[g.h]!.text}]` : g.t)).join("");
    expect(reconstructed).toBe("甲方星河科技，乙方客户[王某]留档");

    // 2. Select “星河” INSIDE <mark class="find-hl">
    const markText = txSpan.querySelector("mark.find-hl")!.firstChild as Text;
    const r2 = document.createRange();
    r2.setStart(markText, 0);
    r2.setEnd(markText, 2);
    r2.getBoundingClientRect = () => new DOMRect(20, 20, 40, 16);
    sel.removeAllRanges();
    sel.addRange(r2);
    act(() => { $("#docScroll")!.dispatchEvent(new MouseEvent("mouseup", { bubbles: true })); });
    expect($("#layer .typegrid")).toBeTruthy();
    press("公司名", "#layer .typegrid");
    const block2 = getState().single!.pages[0]!.at(-1)!;
    const reconstructed2 = (block2.segs ?? []).map((g) => (g.h != null ? `[${getState().single!.hits[g.h]!.text}]` : g.t)).join("");
    expect(reconstructed2).toBe("甲方[星河]科技，乙方客户[王某]留档");
  });

  it("选中全文仅出现 1 次的文本时不显示多处传播选择器", () => {
    go("s2");
    act(() => {
      store.update((d) => {
        d.single!.pages[0]!.push({ k: "p", segs: [{ t: "唯一编号 UNIQUE-ONLY-ONE" }], at: { page: 0, para: 92, sec: "" } });
      });
    });
    selectTextInRun("UNIQUE-ONLY-ONE");
    expect($("#layer .typegrid")).toBeTruthy();
    expect($("#layer .sel-scope")).toBeNull();
  });

  it("真实引擎：全文多处手动涂抹调用多次 addManual 并支持一次性撤销；只读态不弹出且被拦截", async () => {
    vi.useRealTimers();
    act(() => { resetStore(); closeModal(); closePop(); dismissToast(); });
    const fake = new FakeEngine();
    setService(createMockService({ engine: fake }));
    const stop = startLive();
    try {
      fake.units = [
        unit(1, "项目 ALPHA 负责人和项目 ALPHA 成员", []),
        unit(2, "附件关于 ALPHA 的说明", []),
      ];
      // Simulate real kernel behavior: addManual appends a finding to the target unit and returns unique ids;
      // withdrawManual removes that finding id from its unit.
      let nextFindingId = 500;
      const origAdd = fake.addManual.bind(fake);
      fake.addManual = async (job, seq, start, end, category) => {
        await origAdd(job, seq, start, end, category);
        const id = ++nextFindingId;
        const target = fake.units.find((u) => u.seq === seq);
        if (target) target.findings = [...(target.findings ?? []), { id, start, end, category, source: "manual", score: 1, low: false, decision: "redact" }];
        return id;
      };
      const origWithdraw = fake.withdrawManual.bind(fake);
      fake.withdrawManual = async (job, finding) => {
        await origWithdraw(job, finding);
        for (const u of fake.units) u.findings = (u.findings ?? []).filter((f) => f.id !== finding);
      };
      fake.rows = [fake.row(0, "awaiting_review", { pending: 0 })];
      takePaths(["/d/manual.txt"]);
      await waitFor(() => expect(getState().single?.phase).toBe("review"));

      const occ = findManualOccurrences(getState().single!, { k: "0.0.0", st: 3, en: 8, text: "ALPHA" });
      expect(occ).toHaveLength(3);

      selectTextInRun("ALPHA");
      expect($("#layer .sel-scope")!.textContent).toContain("全文共 3 处全部涂抹");
      press("全文共 3 处全部涂抹", "#layer .sel-scope");
      press("电话", "#layer .typegrid");

      await waitFor(() => expect(getState().single!.hits).toHaveLength(3));
      expect(fake.calls.filter((c) => c === "manual")).toHaveLength(3);

      // Undo withdraws all 3 manual findings
      act(() => undoSingle());
      await waitFor(() => expect(getState().single!.hits).toHaveLength(0));
      expect(fake.withdrawn).toEqual([503, 502, 501]);

      // Closed document blocks manual redaction propagation
      act(() => store.update((d) => { d.single!.live!.closed = true; }));
      act(() => addManualRedaction("account", occ[0]!, true));
      expect(getState().single!.hits).toHaveLength(0);
    } finally {
      stop();
      setService(null);
    }
  });
});

describe("Wave 2 · 文档内搜索 (⌘F / Ctrl+F)", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("⌘F 打开搜索栏、高亮正文与命中、支持回车与按钮跳转，输入 J/K/E/C 不触发复核快捷键，Esc 关闭后恢复", () => {
    go("s2");
    expect($(".doc-find")).toBeNull();

    // Open with ⌘F
    key("f", { metaKey: true });
    expect($(".doc-find")).toBeTruthy();

    // Typing “e” / “c” / “j” in search input must NOT change view mode or focus hit
    const input = $('.doc-find input') as HTMLInputElement;
    const focusBefore = getState().single!.focus;
    const modeBefore = getState().single!.mode;
    act(() => {
      input.focus();
      fireEvent.keyDown(input, { key: "e", bubbles: true });
      fireEvent.keyDown(input, { key: "c", bubbles: true });
      fireEvent.keyDown(input, { key: "j", bubbles: true });
    });
    expect(getState().single!.mode).toBe(modeBefore);
    expect(getState().single!.focus).toBe(focusBefore);

    // Search a string present in the sample document (plain text +/or hits)
    typeInto(".doc-find input", "合同");
    expect($(".doc-find-count")!.textContent).toMatch(/^1 \/ \d+$/);
    const total = Number($(".doc-find-count")!.textContent!.split("/")[1]!.trim());
    expect(total).toBeGreaterThan(1);
    expect($$(".find-hl").length + $$(".hit.find-match").length).toBeGreaterThan(0);

    // Enter advances to 2 / N; Shift+Enter returns to 1 / N
    act(() => {
      fireEvent.keyDown(input, { key: "Enter", bubbles: true });
    });
    expect($(".doc-find-count")!.textContent).toBe(`2 / ${total}`);
    act(() => {
      fireEvent.keyDown(input, { key: "Enter", shiftKey: true, bubbles: true });
    });
    expect($(".doc-find-count")!.textContent).toBe(`1 / ${total}`);

    // Unmatched query displays “无匹配”
    typeInto(".doc-find input", "完全不存在的字符串XYZ");
    expect($(".doc-find-count")!.textContent).toBe("无匹配");

    // Escape closes search bar and clears highlights
    key("Escape");
    expect($(".doc-find")).toBeNull();
    expect($$(".find-hl")).toHaveLength(0);

    // Existing shortcuts (E / C / J / ⌘Z) work normally after closing search
    key("e");
    expect(getState().single!.mode).toBe("fx");
    key("c");
    expect(getState().single!.mode).toBe("cmp");
    key("c");
    expect(getState().single!.mode).toBe("orig");
    key("j");
    tick(300);
    expect(getState().single!.focus).toBeGreaterThanOrEqual(0);
  });

  it("工具栏搜索图标与 Ctrl+F 均可切换查找栏", () => {
    go("s2");
    press("文档内查找", ".doc-tools");
    expect($(".doc-find")).toBeTruthy();
    press("关闭查找", ".doc-find");
    expect($(".doc-find")).toBeNull();

    key("f", { ctrlKey: true });
    expect($(".doc-find")).toBeTruthy();
    key("Escape");
    expect($(".doc-find")).toBeNull();
  });
});

describe("Wave 2 · 虚拟滚动大批量文件表 (FilesTab)", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("5,000 份文件批次保持有界 DOM 节点，滚动窗口平滑切换、支持筛选/搜索/键盘回车打开", () => {
    go("b2");
    const bigFiles = Array.from({ length: 5000 }, (_, i) => ({
      i,
      id: "T" + String(i + 1).padStart(4, "0"),
      name: `归档材料_${i + 1}.pdf`,
      ext: "pdf",
      pages: (i % 20) + 1,
      h: { person: 2, phone: 1 },
      imgs: 0,
      st: (i % 10 === 0 ? "bad" : "done") as "bad" | "done",
      t: 0,
      g: [],
      late: [],
      det: true,
      partial: false,
      man: false,
      reason: i % 10 === 0 ? "文件已损坏" : null,
    }));
    act(() => {
      store.update((d) => {
        d.batch!.files = bigFiles;
        d.batch!.n = bigFiles.length;
        d.batch!.tab = "files";
      });
    });

    expect($(".ftbl-card")?.getAttribute("data-total-rows")).toBe("5000");
    expect($(".ftbl-foot")!.textContent).toContain("共 5,000 份");
    // Bounded DOM nodes: far fewer than 5000 (<= 30 rows rendered)
    const renderedTop = $$("tbody tr").length;
    expect(renderedTop).toBeGreaterThan(5);
    expect(renderedTop).toBeLessThanOrEqual(30);
    expect($(".ftbl-viewport")!.textContent).toContain("T0001");

    // Scroll to row ~2500
    const vp = $(".ftbl-viewport") as HTMLDivElement;
    act(() => {
      vp.scrollTop = 2500 * 40;
      vp.dispatchEvent(new Event("scroll"));
    });
    const renderedMid = $$("tbody tr").length;
    expect(renderedMid).toBeGreaterThan(5);
    expect(renderedMid).toBeLessThanOrEqual(30);
    expect($(".ftbl-viewport")!.textContent).toContain("T2501");
    expect($(".ftbl-viewport")!.textContent).not.toContain("T0001");

    // Search jumps directly to T4321 and resets scroll cleanly
    typeInto(".search input", "T4321");
    expect($$("tbody tr")).toHaveLength(1);
    expect($("tbody tr")!.textContent).toContain("归档材料_4321.pdf");

    // Filter chip works accurately
    typeInto(".search input", "");
    press("未导出", ".ftools");
    expect($(".ftbl-card")?.getAttribute("data-total-rows")).toBe("500");
    expect($$("tbody tr").length).toBeLessThanOrEqual(30);

    // Keyboard Enter on a done row opens that batch file
    press("已导出", ".ftools");
    const firstDoneRow = $("tbody tr")!;
    act(() => {
      firstDoneRow.focus();
      fireEvent.keyDown(firstDoneRow, { key: "Enter", bubbles: true });
    });
    expect(getState().view).toBe("single");
    expect(getState().single!.from).toBe("batch");
    expect(getState().single!.name).toBe("归档材料_2.pdf");
  });
});
