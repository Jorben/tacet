import { useEffect, useRef, useState, type RefObject } from "react";
import { createPortal } from "react-dom";
import { Icon, Pill } from "../../ui";
import { extEngine, normalizeSecurityInfo, portalHost, type EngineSecurityInfo } from "../shared/extEngine";

interface SecurityPopoverProps {
  open: boolean;
  downloading: boolean;
  anchorRef: RefObject<HTMLButtonElement | null>;
  onClose: () => void;
}

type LoadState =
  | { kind: "fallback" }
  | { kind: "loading" }
  | { kind: "live"; info: EngineSecurityInfo }
  | { kind: "error" };

function sandboxSummary(state: LoadState): { tag: string; text: string; detail: string; tone: "ok" | "warn" } {
  if (state.kind === "error") {
    return {
      tag: "未确认",
      text: "暂未能读取安全状态",
      detail: "未能从本机引擎获取插件沙箱运行状态，请稍后重试",
      tone: "warn",
    };
  }
  if (state.kind === "loading") {
    return {
      tag: "读取中",
      text: "正在读取 OS 沙箱运行状态…",
      detail: "正在向本机引擎查询插件隔离状态",
      tone: "warn",
    };
  }
  if (state.kind !== "live") {
    return {
      tag: "运行中",
      text: "桌面端默认启用 OS 沙箱",
      detail: "插件运行于无网络只读边界，无法访问文档外路径",
      tone: "ok",
    };
  }
  const { sandboxSupported, sandboxStatus } = state.info;
  if (sandboxSupported) {
    return {
      tag: "运行中",
      text: sandboxStatus ? `已启用 · ${sandboxStatus}` : "已启用 · 无网络只读沙箱",
      detail: "格式与模型插件进程在操作系统级隔离中运行",
      tone: "ok",
    };
  }
  return {
    tag: "部分",
    text: sandboxStatus ? `部分隔离 · ${sandboxStatus}` : "部分隔离 · 进程级托管",
    detail: "当前系统不支持完整 OS 沙箱，已启用句柄代理与进程回收",
    tone: "warn",
  };
}

function formatEventTime(ts: string | number | undefined): string {
  if (ts == null || ts === "") return "";
  if (typeof ts === "number") {
    const d = new Date(ts > 1e12 ? ts : ts * 1000);
    if (!Number.isNaN(d.getTime())) return d.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  }
  return String(ts);
}

/** Local security & privacy transparency card toggled from the title-bar shield button. */
export function SecurityPopover({ open, downloading, anchorRef, onClose }: SecurityPopoverProps) {
  const cardRef = useRef<HTMLDivElement>(null);
  const [state, setState] = useState<LoadState>({ kind: "fallback" });

  useEffect(() => {
    if (!open) return;
    let alive = true;
    const ext = extEngine();
    if (ext?.securityInfo) {
      setState({ kind: "loading" });
      void ext
        .securityInfo()
        .then((raw) => {
          if (alive) setState({ kind: "live", info: normalizeSecurityInfo(raw) });
        })
        .catch(() => {
          if (alive) setState({ kind: "error" });
        });
    } else {
      setState({ kind: "fallback" });
    }
    return () => {
      alive = false;
    };
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (ev: MouseEvent) => {
      const target = ev.target as Node | null;
      if (!target) return;
      if (cardRef.current?.contains(target) || anchorRef.current?.contains(target)) return;
      onClose();
    };
    const onKeyDown = (ev: KeyboardEvent) => {
      if (ev.key === "Escape" && !ev.defaultPrevented) {
        ev.preventDefault();
        onClose();
        anchorRef.current?.focus();
      }
    };
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [open, anchorRef, onClose]);

  if (!open) return null;

  const liveInfo = state.kind === "live" ? state.info : null;
  const isError = state.kind === "error";
  const isLoading = state.kind === "loading";
  const outboundCount = liveInfo ? liveInfo.outboundCount : downloading ? 1 : 0;
  const recent = liveInfo?.recentConnections ?? [];
  const offline = liveInfo ? liveInfo.offlineMode && !downloading : !downloading;
  const storageText = isError
    ? "暂未能读取安全状态"
    : isLoading
      ? "正在读取本地存储保护状态…"
      : liveInfo && (!liveInfo.workspaceEncrypted || !liveInfo.keychainProtected)
        ? [
            liveInfo.workspaceEncrypted ? "工作区已加密" : "工作区未加密",
            liveInfo.keychainProtected ? "系统钥匙串托管" : "未接入系统钥匙串",
          ].join(" · ")
        : "工作区加密保护 · 系统钥匙串托管";
  const storageWarn = isError || isLoading || (!!liveInfo && (!liveInfo.workspaceEncrypted || !liveInfo.keychainProtected));
  const storageTag = isError ? "未确认" : isLoading ? "读取中" : storageWarn ? "需留意" : "已保护";
  const sandbox = sandboxSummary(state);

  return createPortal(
    <div
      ref={cardRef}
      id="securityPopover"
      className="sec-pop"
      role="dialog"
      aria-label="本地安全保障"
    >
      <div className="sec-head">
        <div className="sec-badge" aria-hidden="true">
          <Icon name="shield" size={18} />
        </div>
        <div className="sec-head-text">
          <div className="sec-title">本地安全保障</div>
          <div className="sec-promise">文档内容从不离开本机</div>
        </div>
        <Pill tone={isError || !offline ? "warn" : "ok"}>
          {isError ? "暂未读取" : isLoading ? "读取中" : offline ? "离线运行" : "模型下载中"}
        </Pill>
      </div>

      <div className="sec-list">
        <div className="sec-item">
          <span className="sec-ic" aria-hidden="true">
            <Icon name="globe" size={15} />
          </span>
          <div className="sec-body">
            <div className="sec-row">
              <span className="sec-label">对外网络请求</span>
              <span className="sec-val num" data-sec="outbound">
                {isLoading ? "读取中…" : isError ? "暂未读取" : `${outboundCount} 次`}
              </span>
            </div>
            {isError ? (
              <div className="sec-sub">暂未能读取安全状态，请稍后重试</div>
            ) : recent.length > 0 ? (
              <ul className="sec-conns" aria-label="近期网络连接记录">
                {recent.slice(0, 4).map((ev, i) => (
                  <li key={`${ev.host}-${i}`} className="sec-conn">
                    <span className="sec-conn-host mono">{ev.host || "白名单主机"}</span>
                    <span className="sec-conn-meta">
                      {[ev.purpose, ev.status, formatEventTime(ev.timestamp)].filter(Boolean).join(" · ")}
                    </span>
                  </li>
                ))}
              </ul>
            ) : (
              <div className="sec-sub">
                {downloading ? "仅模型文件经白名单下载，文档数据零外发" : "本会话无文档外发 · 仅模型下载时经 netgate 放行"}
              </div>
            )}
          </div>
        </div>

        <div className="sec-item">
          <span className="sec-ic" aria-hidden="true">
            <Icon name="lock" size={15} />
          </span>
          <div className="sec-body">
            <div className="sec-row">
              <span className="sec-label">本地存储保护</span>
              <span className={storageWarn ? "sec-tag warn" : "sec-tag ok"}>{storageTag}</span>
            </div>
            <div className="sec-sub">{storageText}</div>
          </div>
        </div>

        <div className="sec-item">
          <span className="sec-ic" aria-hidden="true">
            <Icon name="cpu" size={15} />
          </span>
          <div className="sec-body">
            <div className="sec-row">
              <span className="sec-label">插件隔离（OS 沙箱运行状态）</span>
              <span className={`sec-tag ${sandbox.tone}`}>{sandbox.tag}</span>
            </div>
            <div className="sec-sub">{sandbox.text}</div>
            <div className="sec-hint">{sandbox.detail}</div>
          </div>
        </div>
      </div>

      <div className="sec-foot">
        <Icon name="shield" size={13} />
        <span>所有识别、复核与脱敏均在本机执行，文档内容从不离开本机</span>
      </div>
    </div>,
    portalHost(),
  );
}
