import { cancelBatch, openBatchImageMenu, openBatchKeepMenu, openBatchOutputMenu, openBatchSchemeMenu, setBatchMode, showUnprocessableFiles, startBatch, toggleAutoPublish } from "../../actions/batch";
import { homeRelative } from "../../actions/models";
import { MODEL_LABELS } from "../../domain/catalog";
import { fmt } from "../../domain/format";
import { GROUP_PASSWORD } from "../../domain/live";
import { findPresetByName, formatConfidence, modelById, presetConfidence, presetModelId, presetNeedsModel } from "../../domain/presets";
import type { Batch } from "../../domain/types";
import { useAppState } from "../../store";
import { Button, Icon, List, Page, Pill, PillButton, Row, SelectButton, Segmented, Switch } from "../../ui";
import { ModelCard } from "../models/ModelCard";

const MODE_TIPS = {
  guided: "自动处理，例外集中给你",
  strict: "每份文件由你确认后才导出",
} as const;

/** Settings of a batch before it starts. */
export function PrecheckPage({ batch: B }: { batch: Batch }) {
  const presets = useAppState((s) => s.presets);
  const models = useAppState((s) => s.models);
  const pendingOperation = useAppState((s) => !!s.modelPending);
  const modelId = B.modelId || presetModelId(presets, B.preset);
  const model = modelById(models, modelId);
  const needsModel = presetNeedsModel(presets, B.preset);
  const modelReady = model?.status === "ready";
  const formats: Record<string, number> = {};
  B.files.forEach((f) => { if (f.st !== "bad") formats[f.ext] = (formats[f.ext] || 0) + 1; });
  const bad = B.files.filter((f) => f.st === "bad");
  const locked = B.files.filter((f) => f.st !== "bad" && (f.g.includes(GROUP_PASSWORD) || f.g.includes("pwd")));
  const withImages = B.files.filter((f) => f.imgs).length;
  const imageCount = B.files.reduce((a, f) => a + f.imgs, 0);
  const busy = models.some((m) => ["downloading", "verifying", "loading"].includes(m.status));

  const mode: "guided" | "strict" = B.mode === "strict" ? "strict" : "guided";
  const liveDir = B.live?.outputDir ?? "";
  const outputDesc = liveDir ? homeRelative(liveDir) : "输出脱敏副本，不覆盖原文件";
  const outputBtnLabel = liveDir ? "更改位置" : B.out || "默认位置";
  const moreSummary = [
    mode === "strict" ? "严格" : "引导",
    B.imgAct === "remove" ? "图像涂抹" : "图像保留",
    B.autoPub ? "自动导出" : "手动导出",
    B.keep === "0" ? "不保留恢复" : "保留 " + B.keep + " 天",
  ].join(" · ");
  const readiness = needsModel
    ? (model?.name || "所选模型") + " " + (model ? MODEL_LABELS[model.status] : "不可用") + " · 置信度 ≥ " + formatConfidence(presetConfidence(findPresetByName(presets, B.preset), models))
    : "仅规则 · 无需模型";
  const footOut = liveDir ? homeRelative(liveDir) : B.out || "默认位置";
  const footText = readiness + " · 导出至 " + footOut;

  return (
    <Page>
      <div className="pc-head">
        <div className="big num">
          {fmt(B.n)}
          <span className="unit">份</span>
        </div>
        <div className="chips">
          {Object.entries(formats).map(([ext, n]) => (
            <Pill key={ext}>
              {ext.toUpperCase()} {fmt(n)}
            </Pill>
          ))}
          {locked.length > 0 && (
            <Pill tone="warn">
              <Icon name="lock" size={12} strokeWidth={2} />
              需密码 {locked.length}
            </Pill>
          )}
          {bad.length > 0 && (
            <PillButton tone="bad" onClick={(e) => showUnprocessableFiles(e.currentTarget)}>
              <Icon name="alert" size={12} strokeWidth={2} />
              无法处理 {bad.length}
            </PillButton>
          )}
        </div>
      </div>
      <List>
        <Row icon="layers" title="方案">
          <SelectButton onClick={(e) => openBatchSchemeMenu(e.currentTarget)}>{B.preset}</SelectButton>
        </Row>
        <Row
          icon="folder"
          title="导出位置"
          className="pc-out-row"
          description={outputDesc}
          descriptionClassName={liveDir ? "mono" : undefined}
          descriptionProps={liveDir ? { title: liveDir } : undefined}
        >
          <SelectButton className="pc-out-btn" title={liveDir || B.out || undefined} onClick={(e) => openBatchOutputMenu(e.currentTarget)}>
            <span className="pc-out-btn-label">{outputBtnLabel}</span>
          </SelectButton>
        </Row>
        <details className="pc-more">
          <summary className="row pc-more-head">
            <Icon name="chev-r" size={14} className="pc-more-chev" />
            <span className="rl">更多选项</span>
            <span className="muted sm pc-more-summary" title={moreSummary}>{moreSummary}</span>
          </summary>
          <Row icon="sliders" title="方式">
            <Segmented
              value={mode}
              onChange={setBatchMode}
              options={[
                { value: "guided", label: "引导", tooltip: MODE_TIPS.guided },
                { value: "strict", label: "严格", tooltip: MODE_TIPS.strict },
              ]}
            />
          </Row>
          <Row
            icon="image"
            title="图像与嵌入"
            description={imageCount > 0 ? fmt(withImages) + " 份 · " + fmt(imageCount) + " 个" : "发现图像或嵌入文件时的处理方式"}
            descriptionClassName={imageCount > 0 ? "num" : undefined}
          >
            <SelectButton onClick={(e) => openBatchImageMenu(e.currentTarget)}>{B.imgAct === "remove" ? "涂抹" : "保留 · 部分结果"}</SelectButton>
          </Row>
          <Row icon="send" title="验证后自动导出">
            <Switch checked={B.autoPub} label="验证后自动导出" onChange={toggleAutoPublish} />
          </Row>
          <Row icon="clock" title="中断后可恢复">
            <SelectButton onClick={(e) => openBatchKeepMenu(e.currentTarget)}>{B.keep === "0" ? "不保留" : "保留 " + B.keep + " 天"}</SelectButton>
          </Row>
        </details>
      </List>
      {(needsModel || busy) && <ModelCard modelId={modelId} />}
      <div className="pc-foot">
        <span className="muted sm pc-foot-meta" title={footText}>
          <Icon name={needsModel && !modelReady ? "cpu" : "check"} size={13} strokeWidth={2.2} />
          <span className="pc-foot-text">{footText}</span>
        </span>
        <Button variant="ghost" onClick={cancelBatch}>
          取消
        </Button>
        <Button variant="primary" large disabled={pendingOperation} onClick={startBatch}>
          {needsModel && !modelReady ? "准备模型后处理" : "开始处理"}
        </Button>
      </div>
    </Page>
  );
}
