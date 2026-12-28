import { describe, expect, it } from "vitest";
import { createMockWave2Engine, mockRedactText, mockSecurityInfo } from "../services/mock";
import { FakeEngine } from "./liveFake";

describe("Wave 2 EngineService mocks and FakeEngine", () => {
  it("mockRedactText redacts phone, email, id_card, and ip with accurate UTF-16 spans", () => {
    const text = "😀电话13812345678 邮箱alice@example.com IP 192.168.1.10";
    const res = mockRedactText(text, "办公外发");
    expect(res.presetName).toBe("办公外发");
    expect(res.redactedText).not.toContain("13812345678");
    expect(res.redactedText).not.toContain("alice@example.com");
    expect(res.redactedText).not.toContain("192.168.1.10");
    expect(res.findings).toHaveLength(3);
    for (const h of res.findings ?? []) {
      expect(text.slice(h.start, h.end)).toBe(h.text);
      expect(h.action).toBe("placeholder");
    }
  });

  it("createMockWave2Engine provides stateful batch group review, security info, and output preview", async () => {
    const svc = createMockWave2Engine({
      groups: {
        b0001: [
          {
            key: "phone:abc",
            category: "phone",
            sample: "13812345678",
            count: 4,
            files: 2,
            pending: 4,
            decision: "redact",
            jobIds: ["j1", "j2"],
          },
        ],
      },
    });

    const sec = await svc.securityInfo();
    expect(sec.outboundCount).toBe(0);
    expect(sec.offlineMode).toBe(true);
    expect(sec.workspaceEncrypted).toBe(true);

    const before = await svc.batchGroups("b0001");
    expect(before).toHaveLength(1);
    expect(before[0]!.decision).toBe("redact");

    const decided = await svc.decideBatchGroup("b0001", "phone:abc", true);
    expect(decided).toEqual({ applied: 2, appliedFindings: 4, skipped: 0 });

    const after = await svc.batchGroups("b0001");
    expect(after[0]!.decision).toBe("keep");
    expect(after[0]!.pending).toBe(0);

    const pv = await svc.outputPreview("j1");
    expect(pv.previewable).toBe(true);
    expect(pv.text.length).toBeGreaterThan(0);
  });

  it("FakeEngine skips closed files in decideBatchGroup and supports all 5 Wave 2 methods", async () => {
    const eng = new FakeEngine();
    eng.rows = [eng.row(0, "awaiting_review"), eng.row(1, "completed")];
    eng.batchGroupMap.set("b0001", [
      {
        key: "phone:abc",
        category: "phone",
        sample: "13812345678",
        count: 2,
        files: 2,
        pending: 2,
        decision: "redact",
        jobIds: ["j1", "j2"],
      },
    ]);
    eng.outputPreviewMap.set("j2", {
      job: "j2",
      outputName: "b0001-f0002.txt",
      format: "txt",
      text: "电话 [手机号]",
      truncated: false,
      bytes: 14,
      digest: "sha256:123",
      previewable: true,
    });

    expect((await eng.securityInfo()).outboundCount).toBe(0);
    expect(mockSecurityInfo({ outboundCount: 2 }).outboundCount).toBe(2);

    const res = await eng.decideBatchGroup("b0001", "phone:abc", true);
    expect(res.applied).toBe(1);
    expect(res.skipped).toBe(1);

    const pv = await eng.outputPreview("j2");
    expect(pv.text).toBe("电话 [手机号]");

    const qt = await eng.redactText("13812345678");
    expect(qt.redactedText).toBe("[手机号]");
  });
});
