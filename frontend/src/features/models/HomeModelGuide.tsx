import { downloadModel, pauseModel, showModels } from "../../actions/models";
import { MODEL_ERRORS } from "../../domain/catalog";
import { modelById, presetModelId } from "../../domain/presets";
import { useAppState } from "../../store";
import { modelIsBusy } from "../../store/selectors";
import { Button, Icon } from "../../ui";
import { ModelCard } from "./ModelCard";

const sizeLabel = (mib: number): string => (mib >= 1024 ? (mib / 1024).toFixed(1) + " GiB" : mib + " MiB");

/** The notice on the home page that lets the user download the local model inline or jump to model management. */
export function HomeModelGuide() {
  const models = useAppState((s) => s.models);
  const presets = useAppState((s) => s.presets);
  const homePreset = useAppState((s) => s.homePreset);
  const pending = useAppState((s) => s.modelPending);
  if (pending) return <ModelCard modelId={pending.modelId} />;
  const ready = models.filter((m) => m.status === "ready").length;
  const busy = models.filter((m) => modelIsBusy(models, m.id));
  const errors = models.filter((m) => m.status === "error");
  const paused = models.filter((m) => m.status === "paused");
  if (ready && !busy.length && !errors.length && !paused.length) return null;

  const preferred = modelById(models, presetModelId(presets, homePreset)) ?? models.find((m) => m.recommended) ?? models[0];
  const target = busy[0] ?? errors[0] ?? paused[0] ?? preferred;

  let desc: string;
  let sub: string | null = null;
  let showProgress = false;

  if (busy.length && target) {
    if (target.status === "downloading") {
      desc = `正在下载 ${target.name}，可先使用仅规则方案或选择文档。`;
      showProgress = true;
    } else if (target.status === "verifying") {
      desc = `正在校验 ${target.name} 文件完整性，完成后将进行本地试运行。`;
    } else {
      desc = `正在准备本地识别模型 ${target.name}，不会读取你的文档。`;
    }
  } else if (errors.length && target) {
    const errTitle = MODEL_ERRORS[target.error || "offline"][0];
    desc = `模型准备需要处理（${errTitle}），仅规则方案仍可直接使用。`;
  } else if (paused.length && target) {
    desc = "模型下载已暂停，已下载的部分会保留。";
    showProgress = true;
  } else {
    desc = "仅规则方案现已可用（手机号、身份证、邮箱等）；下载本地识别模型后，还可离线识别人名、地址、机构等上下文信息。";
    if (target) {
      sub = target.eligible === false
        ? `${target.name} 需要至少 ${target.minMemoryGiB || 16} GiB 内存，本机暂不支持下载`
        : `${target.name}${target.weightMiB ? " · 约 " + sizeLabel(target.weightMiB) : ""} · 仅下载一次，文档始终留在本机`;
    }
  }

  return (
    <section className={"model-card home-model-notice " + (errors.length ? "error" : "")} data-home-guide aria-label="模型准备引导">
      <span className="model-icon" aria-hidden="true">
        <Icon name={errors.length ? "alert" : "cpu"} size={16} />
      </span>
      <div className="home-model-body">
        <p className="model-desc" role="status" aria-live="polite" aria-atomic="true">
          {desc}
        </p>
        {sub && <div className="home-model-sub">{sub}</div>}
        {showProgress && target && (
          <div className="model-progress home-model-progress">
            <progress max={100} value={target.progress} aria-label={target.name + " 下载进度"} />
            <span className="num">{target.progress}%</span>
          </div>
        )}
      </div>
      <div className="model-actions">
        {busy.length && target ? (
          <>
            {target.status === "downloading" && (
              <Button variant="ghost" onClick={() => pauseModel(target.id)}>
                暂停
              </Button>
            )}
            <Button variant="ghost" onClick={() => showModels(target.id)}>
              查看进度
            </Button>
          </>
        ) : errors.length && target ? (
          <Button variant="primary" onClick={() => showModels(target.id)}>
            查看并处理
          </Button>
        ) : paused.length && target ? (
          <>
            <Button variant="primary" onClick={() => downloadModel(target.id)}>
              继续下载
            </Button>
            <Button variant="ghost" onClick={() => showModels(target.id)}>
              管理模型
            </Button>
          </>
        ) : (
          <>
            <Button variant="primary" disabled={!target || target.eligible === false} onClick={() => target && downloadModel(target.id)}>
              一键下载模型
            </Button>
            <Button variant="ghost" onClick={() => showModels(target?.id)}>
              管理模型
            </Button>
          </>
        )}
      </div>
    </section>
  );
}
