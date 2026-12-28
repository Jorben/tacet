import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { act, waitFor } from "@testing-library/react";
import { getService, setService } from "../services";
import type { TacetService } from "../services/types";
import { store } from "../store";
import { resetDemoBatchGroups } from "../features/batch/BatchValueGroups";
import type {
  EngineBatchValueGroup,
  EngineOutputPreview,
  EngineQuickTextResult,
  EngineSecurityInfo,
  ExtendedEngineService,
} from "../features/shared/extEngine";
import { FakeEngine } from "./liveFake";
import { $, $$, button, click, go, key, mountApp, press, type as typeInto, win } from "./helpers";

beforeAll(mountApp);

let baseService: TacetService;
let copied: string[] = [];

beforeEach(() => {
  baseService = getService();
  copied = [];
  resetDemoBatchGroups();
  Object.defineProperty(navigator, "clipboard", {
    configurable: true,
    value: {
      writeText: vi.fn(async (t: string) => {
        copied.push(t);
      }),
    },
  });
});

afterEach(() => {
  setService(baseService);
  vi.restoreAllMocks();
});

function installExtendedEngine(ext: Partial<ExtendedEngineService>): FakeEngine {
  const fake = new FakeEngine();
  Object.assign(fake, ext);
  setService({ ...baseService, engine: fake as unknown as TacetService["engine"] });
  return fake;
}

describe("本地安全保障弹层（TitleBar + SecurityPopover）", () => {
  it("点击标题栏盾牌按钮展开本地安全面板，支持点击外部与 Esc 关闭", () => {
    go("home");
    const shield = $("#networkState") as HTMLButtonElement;
    expect(shield.tagName).toBe("BUTTON");
    expect(shield.getAttribute("aria-haspopup")).toBe("dialog");
    expect(shield.getAttribute("aria-expanded")).toBe("false");

    click(shield);
    expect(shield.getAttribute("aria-expanded")).toBe("true");
    const pop = $("#securityPopover")!;
    expect(pop).toBeTruthy();
    expect(pop.textContent).toContain("本地安全保障");
    expect(pop.textContent).toContain("文档内容从不离开本机");
    expect(pop.textContent).toContain("0 次");
    expect(pop.textContent).toContain("工作区加密保护 · 系统钥匙串托管");
    expect(pop.textContent).toContain("OS 沙箱运行状态");

    // Esc closes and returns focus to shield button
    key("Escape");
    expect($("#securityPopover")).toBeNull();
    expect(shield.getAttribute("aria-expanded")).toBe("false");

    // Re-open and close by clicking outside
    click(shield);
    expect($("#securityPopover")).toBeTruthy();
    act(() => {
      document.body.dispatchEvent(new MouseEvent("mousedown", { bubbles: true }));
    });
    expect($("#securityPopover")).toBeNull();
  });

  it("真实引擎 securityInfo() 可用时如实展示外发请求记录、密钥保护与 OS 沙箱状态", async () => {
    const info: EngineSecurityInfo = {
      outboundCount: 2,
      recentConnections: [
        { host: "huggingface.co", purpose: "模型下载", status: "已校验", timestamp: 1735392001 },
      ],
      workspaceEncrypted: true,
      keychainProtected: false,
      sandboxSupported: false,
      sandboxStatus: "无 Seatbelt 权限",
      offlineMode: true,
    };
    const securityInfo = vi.fn(async () => info);
    installExtendedEngine({ securityInfo });
    go("home");

    click("#networkState");
    await waitFor(() => expect(securityInfo).toHaveBeenCalledTimes(1));
    await waitFor(() => expect($("#securityPopover")!.textContent).toContain("2 次"));

    const text = $("#securityPopover")!.textContent!;
    expect(text).toContain("huggingface.co");
    expect(text).toContain("模型下载");
    expect(text).toContain("未接入系统钥匙串");
    expect(text).toContain("部分隔离 · 无 Seatbelt 权限");
    expect(text).toContain("文档内容从不离开本机");

    key("Escape");
    expect($("#securityPopover")).toBeNull();
  });

  it("真实引擎 securityInfo() 失败时如实提示暂未能读取安全状态，不伪造绿色运行中/0 次", async () => {
    const securityInfo = vi.fn(async () => {
      throw new Error("INTERNAL_ERROR");
    });
    installExtendedEngine({ securityInfo });
    go("home");

    click("#networkState");
    await waitFor(() => expect(securityInfo).toHaveBeenCalledTimes(1));
    await waitFor(() => expect($("#securityPopover")!.textContent).toContain("暂未能读取安全状态"));

    const text = $("#securityPopover")!.textContent!;
    expect(text).toContain("暂未读取");
    expect(text).toContain("未确认");
    expect(text).not.toContain("0 次");
    expect(text).not.toContain("已保护");
    expect(text).not.toContain("运行中");
    expect(text).not.toContain("离线运行");

    key("Escape");
    expect($("#securityPopover")).toBeNull();
  });
});

describe("首页 ⌘V 粘贴文本快速脱敏（HomePage + QuickTextModal）", () => {
  it("点击入口按钮打开快速文本脱敏，支持示例检测、逐项开关与一键复制", async () => {
    go("home");
    press("粘贴文本快速脱敏");
    expect($("[data-modal=quick-text]")).toBeTruthy();
    expect($(".qt-modal")!.textContent).toContain("零文件写入磁盘");

    press("填入示例", ".qt-modal");
    const out = () => $("[data-qt=output]")!.textContent!;
    expect(out()).not.toContain("13812345678");
    expect(out()).not.toContain("wangxm@xinghe.cn");
    expect(out()).not.toContain("11010519491231002X");
    expect(out()).not.toContain("10.12.0.8");

    // Toggle the phone hit to 保留 -> phone reappears in output
    const phoneBtn = $$(".qt-toggle").find((b) => b.getAttribute("aria-label")?.includes("13812345678"))!;
    expect(phoneBtn.textContent).toBe("涂抹");
    click(phoneBtn);
    expect(phoneBtn.textContent).toBe("已保留");
    expect(out()).toContain("13812345678");
    expect(out()).not.toContain("wangxm@xinghe.cn");

    // Copy redacted text
    press("复制脱敏文本", ".qt-modal");
    await waitFor(() => expect(copied).toHaveLength(1));
    expect(copied[0]).toContain("13812345678");
    expect(copied[0]).not.toContain("wangxm@xinghe.cn");
    expect($(".toast")!.textContent).toContain("已复制脱敏文本");

    key("Escape");
    expect($("[data-modal=quick-text]")).toBeNull();
  });

  it("首页直接 ⌘V 粘贴文本自动弹出并预填快速脱敏窗口；输入框聚焦或粘贴文件时不误触发", () => {
    go("home");
    const dispatchPaste = (text: string, files: File[] = [], target: EventTarget = document) => {
      const ev = new Event("paste", { bubbles: true, cancelable: true }) as ClipboardEvent;
      Object.defineProperty(ev, "clipboardData", {
        value: {
          getData: (t: string) => (t === "text/plain" ? text : ""),
          files,
        },
      });
      act(() => {
        target.dispatchEvent(ev);
      });
    };

    // Pasting files should not open quick text modal
    dispatchPaste("ignored.pdf", [new File(["x"], "ignored.pdf")]);
    expect($("[data-modal=quick-text]")).toBeNull();

    // Pasting while an input element is focused should not hijack paste
    const input = document.createElement("input");
    document.body.appendChild(input);
    input.focus();
    dispatchPaste("13812345678", [], input);
    expect($("[data-modal=quick-text]")).toBeNull();
    input.remove();

    // Pasting plain text opens QuickTextModal prefilled and redacted immediately
    dispatchPaste("联系邮箱 ops@demo.org，电话 13900001111，IP 192.168.1.9");
    expect($("[data-modal=quick-text]")).toBeTruthy();
    expect(($("#qtInput") as HTMLTextAreaElement).value).toContain("ops@demo.org");
    const out = $("[data-qt=output]")!.textContent!;
    expect(out).not.toContain("ops@demo.org");
    expect(out).not.toContain("13900001111");
    expect(out).not.toContain("192.168.1.9");

    // Closing cleans up
    press("关闭", ".qt-modal");
    expect($("[data-modal=quick-text]")).toBeNull();
  });

  it("真实引擎 redactText() 可用时调用内核识别并支持逐项覆盖（含 placeholder / delete / keep 动作）", async () => {
    const result: EngineQuickTextResult = {
      redactedText: "客户  手机 [手机号] 备注 内部",
      presetName: "办公外发",
      findings: [
        { start: 3, end: 11, category: "organization", text: "星河科技有限公司", replacement: "", action: "delete" },
        { start: 15, end: 26, category: "phone", text: "13812345678", replacement: "[手机号]", action: "placeholder" },
        { start: 30, end: 32, category: "other", text: "内部", replacement: "内部", action: "keep" },
      ],
    };
    const redactText = vi.fn(async () => result);
    installExtendedEngine({ redactText });
    go("home");

    press("粘贴文本快速脱敏");
    typeInto("#qtInput", "客户 星河科技有限公司 手机 13812345678 备注 内部");
    await waitFor(() => expect(redactText).toHaveBeenCalled());
    await waitFor(() => expect($("[data-qt=output]")!.textContent).toBe("客户  手机 [手机号] 备注 内部"));

    // Policy "keep" findings must not appear as active redaction toggles
    expect($$(".qt-toggle").find((b) => b.getAttribute("aria-label")?.includes("内部"))).toBeUndefined();

    // Toggle phone to keep -> deleted organization MUST stay deleted (""), never overwritten by fallback mask
    const phoneToggle = $$(".qt-toggle").find((b) => b.getAttribute("aria-label")?.includes("13812345678"))!;
    click(phoneToggle);
    expect($("[data-qt=output]")!.textContent).toBe("客户  手机 13812345678 备注 内部");

    // Toggle organization to keep -> restores organization text cleanly
    const orgToggle = $$(".qt-toggle").find((b) => b.getAttribute("aria-label")?.includes("星河科技有限公司"))!;
    click(orgToggle);
    expect($("[data-qt=output]")!.textContent).toBe("客户 星河科技有限公司 手机 13812345678 备注 内部");

    key("Escape");
  });
});

describe("单份完成页与批次结果页最后一公里（SingleDone + ResultPage）", () => {
  it("文本格式（txt/md/csv/json 等）显示复制脱敏文本与预览最终成品，复制内容遵循复核决策", async () => {
    go("s2");
    act(() => {
      store.update((d) => {
        d.single!.phase = "done";
        d.single!.name = "客户记录.txt";
        d.single!.ext = "txt";
        if (d.single!.hits[0]) d.single!.hits[0].state = "keep";
      });
    });

    expect(button("复制脱敏文本")).toBeTruthy();
    expect(button("预览最终成品")).toBeTruthy();

    press("复制脱敏文本");
    await waitFor(() => expect(copied).toHaveLength(1));
    expect(copied[0]!.length).toBeGreaterThan(20);
    expect($(".toast")!.textContent).toContain("已复制脱敏文本");

    // Open read-only final preview modal
    press("预览最终成品");
    const modal = $("[data-modal=output-preview]")!;
    expect(modal).toBeTruthy();
    expect(modal.textContent).toContain("最终成品预览");
    expect(modal.textContent).toContain("已通过输出验证");
    expect($("[data-op=text]", modal)!.textContent).toBe(copied[0]);

    key("Escape");
    expect($("[data-modal=output-preview]")).toBeNull();
  });

  it("真实引擎 outputPreview(job) 可用时，复制与预览均读取内核已验证输出", async () => {
    const preview: EngineOutputPreview = {
      job: "j1",
      outputName: "说明_已脱敏.md",
      text: "验证后成品：电话 [手机号]，邮箱 [邮箱]",
      format: "md",
      truncated: true,
      bytes: 128,
      digest: "abcdef1234567890abcdef",
      previewable: true,
    };
    const outputPreview = vi.fn(async () => preview);
    installExtendedEngine({ outputPreview });
    go("s2");
    act(() => {
      store.update((d) => {
        d.single!.phase = "done";
        d.single!.name = "说明.md";
        d.single!.ext = "md";
        d.single!.live = {
          batch: "b1",
          job: "j1",
          findingOf: [],
          seqOf: [],
          truncated: false,
          output: "说明_已脱敏.md",
          digest: "abcdef1234567890abcdef",
        };
      });
    });

    press("复制脱敏文本");
    await waitFor(() => expect(outputPreview).toHaveBeenCalledWith("j1"));
    await waitFor(() => expect(copied).toContain("验证后成品：电话 [手机号]，邮箱 [邮箱]"));
    expect($(".toast")!.textContent).toContain("已复制脱敏文本（仅前段，全文请查看导出文件）");

    press("预览最终成品");
    await waitFor(() => expect($("[data-op=text]")!.textContent).toBe("验证后成品：电话 [手机号]，邮箱 [邮箱]"));
    expect($("[data-modal=output-preview]")!.textContent).toContain("仅展示前段内容");
    expect($("[data-modal=output-preview]")!.textContent).toContain("abcdef123456");

    press("关闭", "[data-modal=output-preview]");
    expect($("[data-modal=output-preview]")).toBeNull();
  });

  it("真实引擎 outputPreview(job) 返回空文本或 previewable=false 时，不回退复制未验证的本地重构内容", async () => {
    const outputPreview = vi.fn(async (): Promise<EngineOutputPreview> => ({
      job: "j-empty",
      outputName: "记录_已脱敏.txt",
      text: "",
      format: "txt",
      truncated: false,
      bytes: 0,
      digest: "sha256:000",
      previewable: false,
    }));
    installExtendedEngine({ outputPreview });
    go("s2");
    act(() => {
      store.update((d) => {
        d.single!.phase = "done";
        d.single!.name = "记录.txt";
        d.single!.ext = "txt";
        d.single!.live = {
          batch: "b1",
          job: "j-empty",
          findingOf: [],
          seqOf: [],
          truncated: false,
          output: "记录_已脱敏.txt",
        };
      });
    });

    press("复制脱敏文本");
    await waitFor(() => expect(outputPreview).toHaveBeenCalledWith("j-empty"));
    await waitFor(() => expect($(".toast")!.textContent).toContain("未能读取已验证的导出文本"));
    expect(copied).toHaveLength(0);

    press("预览最终成品");
    await waitFor(() => expect($("[data-modal=output-preview]")!.textContent).toContain("暂无文本预览"));
    expect($("[data-op=text]")).toBeNull();
    key("Escape");
  });

  it("非文本格式（PDF）在完成页不显示直接复制文本按钮，提供预览最终成品入口", () => {
    go("s2");
    act(() => {
      store.update((d) => {
        d.single!.phase = "done";
      });
    });
    expect(win()).not.toContain("复制脱敏文本");
    expect(button("预览最终成品")).toBeTruthy();
    press("预览最终成品");
    expect($("[data-modal=output-preview]")).toBeTruthy();
    key("Escape");
  });

  it("批次结果页提供预览成品弹层，展示已导出文件并支持关闭", () => {
    go("b3");
    expect(button("预览成品")).toBeTruthy();
    press("预览成品");
    const modal = $("[data-modal=batch-preview]")!;
    expect(modal).toBeTruthy();
    expect(modal.textContent).toContain("已导出成品预览");
    expect($$(".bp-item", modal).length).toBeGreaterThan(0);
    key("Escape");
    expect($("[data-modal=batch-preview]")).toBeNull();
  });
});

describe("批次按相同敏感词批量处理（TodoTab + ReviewPage + BatchValueGroups）", () => {
  it("待处理页展示跨文件重复敏感词分组，支持一键全批次涂抹/保留，并在复核页可切换查看", () => {
    go("b2");
    expect(win()).toContain("按相同敏感词批量处理");
    expect(win()).toContain("星河科技有限公司");

    const row = $$(".bvg-row").find((r) => r.textContent!.includes("星河科技有限公司"))!;
    expect(row.textContent).toMatch(/46 处.*18 份/);

    press("全批次保留", ".bvg-row");
    expect($(".toast")!.textContent).toContain("全批次保留");
    expect(row.textContent).toContain("全批次保留");

    press("全批次涂抹", ".bvg-row");
    expect($(".toast")!.textContent).toContain("全批次涂抹");

    // In ReviewPage, user can switch to 按相同敏感词 tab and back to 逐项复核
    go("b5");
    expect($("#rvq")).toBeTruthy();
    press("按相同敏感词", ".rvw-bar");
    expect($(".rvw-groups-pane")).toBeTruthy();
    expect($(".rvw-groups-pane")!.textContent).toContain("星河科技有限公司");
    press("逐项复核", ".rvw-bar");
    expect($("#rvq")).toBeTruthy();

    // And ReviewPanel has a direct entry to grouped review
    press("按相同敏感词批量处理", ".rvp");
    expect($(".rvw-groups-pane")).toBeTruthy();
  });

  it("真实引擎 batchGroups / decideBatchGroup：内核确认后才更新状态并如实提示跳过的已导出文件；失败不伪造成功", async () => {
    let groups: EngineBatchValueGroup[] = [
      { key: "hmac:org:xinghe", category: "organization", sample: "星河科技有限公司", count: 46, files: 18, pending: 12, decision: "mixed", jobIds: ["j1", "j2"] },
      { key: "hmac:phone:138", category: "phone", sample: "13812345678", count: 14, files: 7, pending: 4, decision: "redact", jobIds: ["j1"] },
    ];
    let releaseDecide: (() => void) | null = null;
    const batchGroups = vi.fn(async () => groups);
    const decideBatchGroup = vi.fn(async (_batch: string, keyStr: string, keep: boolean) => {
      if (keyStr === "hmac:phone:138") throw new Error("STORE_FAILED");
      await new Promise<void>((r) => {
        releaseDecide = r;
      });
      groups = groups.map((g) => (g.key === keyStr ? { ...g, decision: keep ? "keep" : "redact", pending: 0 } : g));
      return { applied: 15, appliedFindings: 30, skipped: 3 };
    });

    installExtendedEngine({ batchGroups, decideBatchGroup });
    go("b2");
    act(() => {
      store.update((d) => {
        d.batch!.live = { id: "b-live-1", jobs: ["j1", "j2"], outputDir: "/tmp/out" };
      });
    });

    await waitFor(() => expect(batchGroups).toHaveBeenCalledWith("b-live-1"));
    await waitFor(() => expect($(".bvg-section")!.getAttribute("data-bvg-mode")).toBe("live"));

    // Click 全批次保留 on 星河科技有限公司 — should NOT update before kernel resolves
    const orgRow = $$(".bvg-row").find((r) => r.textContent!.includes("星河科技有限公司"))!;
    const keepBtn = button("星河科技有限公司 全批次保留", orgRow);
    click(keepBtn);
    expect(decideBatchGroup).toHaveBeenCalledWith("b-live-1", "hmac:org:xinghe", true);
    // While in flight: button disabled and status still 待统一
    expect(keepBtn.hasAttribute("disabled")).toBe(true);
    expect(orgRow.textContent).toContain("待统一");

    // Resolve kernel write -> refreshes groups and shows applied + skipped count
    act(() => releaseDecide?.());
    await waitFor(() => expect(orgRow.textContent).toContain("全批次保留"));
    expect($(".toast")!.textContent).toContain("15 份生效，3 份已进入导出未更改");

    // Failed write on phone row must not falsely flip state to keep
    const phoneRow = $$(".bvg-row").find((r) => r.textContent!.includes("13812345678"))!;
    const phoneKeep = button("13812345678 全批次保留", phoneRow);
    click(phoneKeep);
    await waitFor(() => expect($(".toast")!.textContent).toContain("STORE_FAILED"));
    expect(phoneRow.textContent).toContain("全批次涂抹");
    expect(phoneRow.textContent).not.toContain("已对「13812345678」执行全批次保留");
  });

  it("真实批次在引擎未提供 batchGroups 时，绝不泄露演示分组（如星河科技有限公司）", () => {
    installExtendedEngine({ batchGroups: undefined });
    go("b2");
    act(() => {
      store.update((d) => {
        d.batch!.live = { id: "b-live-no-api", jobs: ["j1"], outputDir: "/tmp/out" };
      });
    });

    const sec = $(".bvg-section")!;
    expect(sec.getAttribute("data-bvg-mode")).toBe("unavailable");
    expect(sec.textContent).toContain("暂未提供跨文件相同敏感词汇总");
    expect(sec.textContent).not.toContain("星河科技有限公司");
    expect(sec.textContent).not.toContain("13812345678");
    expect($$(".bvg-row", sec)).toHaveLength(0);
  });
});
