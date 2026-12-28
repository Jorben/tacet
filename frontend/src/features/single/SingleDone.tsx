import { useCallback, useState } from "react";
import { errorText } from "../../actions/live";
import { goTo } from "../../actions/navigation";
import { revealOutput } from "../../actions/single";
import { outputName } from "../../domain/format";
import { keptImageCount, redactedCount } from "../../domain/single";
import type { Single } from "../../domain/types";
import { toast } from "../../overlay/store";
import { useAppState } from "../../store";
import { Button, Center, Icon, LinkButton, ResultCard } from "../../ui";
import {
  copyToClipboard,
  extEngine,
  isTextFormat,
  normalizeOutputPreview,
  renderDemoRedactedText,
} from "../shared/extEngine";
import { OutputPreviewModal } from "./OutputPreviewModal";

/** A single file has been exported. Also shows archived results from “最近”. */
export function SingleDone({ single, onManifest }: { single: Single; onManifest: () => void }) {
  const categories = useAppState((s) => s.categories);
  const [previewOpen, setPreviewOpen] = useState(false);
  const [copying, setCopying] = useState(false);
  const closePreview = useCallback(() => setPreviewOpen(false), []);

  const red = redactedCount(single);
  const kept = single.hits.length - red;
  const keptImages = keptImageCount(single);
  const partial = keptImages > 0;
  const textBased = isTextFormat(single.ext);

  const handleCopyText = async () => {
    if (copying) return;
    setCopying(true);
    try {
      const ext = extEngine();
      let text = "";
      let truncated = false;
      if (single.live?.job && ext?.outputPreview) {
        const res = normalizeOutputPreview(await ext.outputPreview(single.live.job));
        text = res.previewable ? res.text : "";
        truncated = !!res.truncated;
        if (!text) {
          toast("未能读取已验证的导出文本，请打开所在位置查看");
          return;
        }
      } else {
        text = renderDemoRedactedText(single, categories);
        truncated = !!single.live?.truncated;
      }
      if (!text) {
        toast("未能读取导出文本内容");
        return;
      }
      const ok = await copyToClipboard(text);
      if (!ok) {
        toast("复制失败，请手动在预览中复制");
      } else if (truncated) {
        toast("已复制脱敏文本（仅前段，全文请查看导出文件）");
      } else {
        toast("已复制脱敏文本");
      }
    } catch (err) {
      toast(errorText(err));
    } finally {
      setCopying(false);
    }
  };

  return (
    <Center>
      <ResultCard
        warn={partial}
        title={partial ? "已导出部分结果" : "已导出"}
        subtitle={
          <div className="fn">
            <Icon name="folder" size={13} />
            {single.out} / {single.live ? (single.live.output ?? "") : outputName(single.name, single.ext)}
          </div>
        }
        stats={[
          { value: red, label: "涂抹" },
          { value: kept, label: "保留" },
          { value: single.imgs.length - keptImages, label: "涂抹图像" },
          ...(partial ? [{ value: keptImages, label: "未检查图像", warn: true }] : []),
        ]}
        disclaimer
      >
        <div className="acts">
          <Button variant="primary" icon="folder" onClick={revealOutput}>
            打开所在位置
          </Button>
          {textBased ? (
            <Button icon="copy" disabled={copying} onClick={() => void handleCopyText()}>
              {copying ? "读取中…" : "复制脱敏文本"}
            </Button>
          ) : (
            <Button icon="eye" onClick={() => setPreviewOpen(true)}>
              预览最终成品
            </Button>
          )}
        </div>
        <div className="acts acts-sec">
          {textBased && (
            <Button className="done-sec-btn" variant="ghost" icon="eye" onClick={() => setPreviewOpen(true)}>
              预览最终成品
            </Button>
          )}
          <Button className="done-sec-btn" variant="ghost" icon="list" onClick={onManifest}>
            查看清单
          </Button>
          <LinkButton onClick={() => goTo("home")}>再处理一份</LinkButton>
        </div>
      </ResultCard>
      <OutputPreviewModal open={previewOpen} single={single} onClose={closePreview} />
    </Center>
  );
}
