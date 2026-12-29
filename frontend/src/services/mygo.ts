import { currentWindow, isMyGo, runtime } from "mygo-runtime";
import { Service, events } from "../mygo";
import type {
  ConfigItem,
  ConfigVersion,
  EngineBatch,
  EngineBatchValueGroup,
  EngineCategory,
  EngineFile,
  EngineModelRuntime,
  EnginePagePreview,
  EnginePlugin,
  EnginePresetTest,
  EngineService,
  EngineSettings,
  EngineUndoResult,
  EngineUnit,
  HostKind,
  TacetService,
} from "./types";

/** Must match internal/gui/window.go EventCloseRequested. */
export const EVENT_CLOSE_REQUESTED = "tacet:close-requested";
/** Must match internal/gui/tray.go EventQuitRequested. */
export const EVENT_QUIT_REQUESTED = "tacet:quit-requested";
/** Must match internal/gui/service.go EventBatchChanged and EventFilesDropped. */
export const EVENT_BATCH_CHANGED = "tacet:batch-changed";
export const EVENT_FILES_DROPPED = "tacet:files-dropped";

function hostKind(): HostKind {
  if (!isMyGo()) return "browser";
  const platform = runtime().platform;
  if (platform === "darwin") return "darwin";
  if (platform === "win32") return "windows";
  return "linux";
}

const engine: EngineService = {
  async info() {
    const i = await Service.appInfo();
    return { name: i.name, version: i.version, ready: i.ready, problem: i.problem };
  },
  async pickFiles() { return (await Service.pickFiles()) ?? []; },
  pickFolder: () => Service.pickFolder(),
  defaultOutputDir: () => Service.defaultOutputDir(),
  workspaceInfo: () => Service.workspaceInfo(),
  openWorkspace: () => Service.openWorkspace(),
  importFiles: (a) => Service.importFiles({ files: a.files, quick: a.quick, preset: a.preset ?? "", outputDir: a.outputDir ?? "" }) as Promise<EngineBatch>,
  async unfinished() { return ((await Service.unfinishedBatches()) ?? []) as EngineBatch[]; },
  preflight: (b) => Service.preflight(b) as Promise<EngineBatch>,
  start: (a) => Service.start({ batch: a.batch, preset: a.preset ?? "", outputDir: a.outputDir ?? "", authorize: a.authorize, allowPartial: a.allowPartial, mode: a.mode ?? "" }),
  async files(b, offset, limit) { return ((await Service.batchFiles(b, offset, limit)) ?? []) as EngineFile[]; },
  status: (b, limit) => Service.batchStatus(b, limit) as Promise<EngineBatch>,
  publish: (b, partial, dir) => Service.publishBatch(b, partial, dir ?? ""),
  pause: (b) => Service.pauseBatch(b),
  resume: (b) => Service.resumeBatch(b),
  cancel: (b) => Service.cancelBatch(b),
  clean: (b) => Service.cleanBatch(b),
  cancelFile: (job) => Service.cancelFile(job),
  cleanFile: (job) => Service.cleanFile(job),
  retry: (b, files) => Service.retryFiles(b, files),
  unlock: (job, pw) => Service.unlockFile(job, pw),
  async documentUnits(job, after, limit) { return ((await Service.documentUnits(job, after, limit)) ?? []) as EngineUnit[]; },
  pagePreview: (job, page, dpi) => Service.pagePreview(job, page, dpi) as Promise<EnginePagePreview>,
  async plugins() { return ((await Service.plugins()) ?? []) as EnginePlugin[]; },
  async models() { return ((await Service.models()) ?? []) as EngineModelRuntime[]; },
  async categories() { return ((await Service.categories()) ?? []) as EngineCategory[]; },
  downloadModel: (id) => Service.downloadModel(id),
  pauseModel: (id) => Service.pauseModel(id),
  discardModel: (id) => Service.discardModel(id),
  prepareModel: (id) => Service.prepareModel(id),
  openModelDirectory: (id) => Service.openModelDirectory(id),
  settings: () => Service.settings() as Promise<EngineSettings>,
  saveSettings: (s) => Service.saveSettings(s as never) as Promise<EngineSettings>,
  saveConfigFile: (n, t) => Service.saveConfigFile(n, t),
  openConfigFile: () => Service.openConfigFile(),
  async configList(kind) { return ((await Service.configList(kind)) ?? []) as ConfigItem[]; },
  configCreate: (k, n, note, c) => Service.configCreate(k, n, note, c) as Promise<ConfigItem>,
  configSave: (id, v, n, note, c) => Service.configSave(id, v, n, note, c) as Promise<ConfigItem>,
  configCopy: (id, n) => Service.configCopy(id, n) as Promise<ConfigItem>,
  configDelete: (id, v) => Service.configDelete(id, v),
  async configHistory(id) { return ((await Service.configHistory(id)) ?? []) as ConfigVersion[]; },
  configRollback: (id, v, r) => Service.configRollback(id, v, r) as Promise<ConfigItem>,
  testPreset: (preset, text) => Service.testPreset(preset, text) as Promise<EnginePresetTest>,
  decideFinding: (job, finding, keep) => Service.decideFinding(job, finding, keep),
  decide: (job, ds) => Service.decideFindings(job, ds),
  undoDecision: (job) => Service.undoDecision(job) as Promise<EngineUndoResult>,
  confirm: (job) => Service.confirmFile(job),
  skip: (job) => Service.skipFile(job),
  addManual: (job, seq, start, end, category) => Service.addManualRedaction(job, seq, start, end, category),
  withdrawManual: (job, finding) => Service.withdrawManualRedaction(job, finding),
  securityInfo: () => Service.securityInfo(),
  async batchGroups(batch) { return ((await Service.batchGroups(batch)) ?? []) as EngineBatchValueGroup[]; },
  decideBatchGroup: (batch, groupKey, keep) => Service.decideBatchGroup(batch, groupKey, keep),
  redactText: (text, preset) => Service.redactText(text, preset ?? ""),
  outputPreview: (job) => Service.outputPreview(job),
  onBatchChanged(handler) { return events.tacetBatchChanged.on((b) => handler(b as EngineBatch)); },
  onFilesDropped(handler) { return events.tacetFilesDropped.on((files) => handler(files ?? [])); },
};

/** Adapter over the MyGo runtime and the generated internal/gui binding. */
export const mygoService: TacetService = {
  engine,
  get host() {
    return hostKind();
  },
  async appInfo() {
    const info = await Service.appInfo();
    return { name: info.name, version: info.version };
  },
  async minimiseWindow() {
    await currentWindow.minimize();
  },
  async hideWindow() {
    await Service.hideWindow();
  },
  async quitApp() {
    await Service.quitApp();
  },
  async openUrl(url) {
    await Service.openURL(url);
  },
  onQuitRequested(handler) {
    return events.tacetQuitRequested.on(() => handler());
  },
  onCloseRequested(handler) {
    const off = events.tacetCloseRequested.on(() => handler());
    // Tell the host a handler exists; before this the native close behaviour stays.
    void Service.closeHandlerReady();
    return off;
  },
};
