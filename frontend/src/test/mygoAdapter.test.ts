import { afterEach, describe, expect, it, vi } from "vitest";
import { pageUrl } from "../features/single/document/RasterPage";
import { getService, inDesktopHost, setService } from "../services";
import { mockService } from "../services/mock";
import { mygoService } from "../services/mygo";
import type { EngineBatch } from "../services/types";

type Listener = (payload: unknown) => void;

function installFakeMyGo(platform: "darwin" | "win32" | "linux" = "darwin") {
  const calls: { method: string; args: unknown[] }[] = [];
  const listeners = new Map<string, Set<Listener>>();
  const minimize = vi.fn(async () => {});

  const fakeRuntime = {
    platform,
    windowId: 1,
    version: "1.0.0-beta.18",
    locale: "zh-CN",
    dir: "ltr" as const,
    windowActive: true,
    preferences: { accent: null, reduceMotion: false, reduceTransparency: false, highContrast: false, textScale: 1 },
    call: vi.fn(async (method: string, ...args: unknown[]) => {
      calls.push({ method, args });
      if (method === "Service.AppInfo") return { name: "Tacet", version: "1.0.0", ready: true };
      return undefined;
    }),
    callWith: vi.fn(async (method: string, args: unknown[]) => {
      calls.push({ method, args });
      if (method === "Service.AppInfo") return { name: "Tacet", version: "1.0.0", ready: true };
      return undefined;
    }),
    channel: vi.fn(),
    source: vi.fn(),
    on: vi.fn((name: string, listener: Listener) => {
      let set = listeners.get(name);
      if (!set) {
        set = new Set();
        listeners.set(name, set);
      }
      set.add(listener);
      return () => {
        set?.delete(listener);
      };
    }),
    once: vi.fn((name: string, listener: Listener) => {
      const off = fakeRuntime.on(name, (payload: unknown) => {
        off();
        listener(payload);
      });
      return off;
    }),
    window: {
      minimize,
      maximize: vi.fn(async () => {}),
      unmaximize: vi.fn(async () => {}),
      toggleMaximize: vi.fn(async () => {}),
      isMaximized: vi.fn(async () => false),
      isMinimized: vi.fn(async () => false),
      toggleFullScreen: vi.fn(async () => {}),
      setFullScreen: vi.fn(async () => {}),
      isFullScreen: vi.fn(async () => false),
      close: vi.fn(async () => {}),
      setTitle: vi.fn(async () => {}),
      focus: vi.fn(async () => {}),
      isFocused: vi.fn(async () => true),
      setSize: vi.fn(async () => {}),
      setPosition: vi.fn(async () => {}),
      center: vi.fn(async () => {}),
      setAlwaysOnTop: vi.fn(async () => {}),
      isAlwaysOnTop: vi.fn(async () => false),
      getBounds: vi.fn(async () => ({ x: 0, y: 0, width: 1180, height: 760 })),
    },
  };

  (window as unknown as { mygo?: unknown }).mygo = fakeRuntime;
  return {
    calls,
    minimize,
    emit(name: string, payload?: unknown) {
      listeners.get(name)?.forEach((fn) => fn(payload));
    },
  };
}

afterEach(() => {
  delete (window as unknown as { mygo?: unknown }).mygo;
  setService(null);
});

describe("MyGo host detection and service selection", () => {
  it("falls back to mockService when window.mygo is absent", () => {
    expect(inDesktopHost()).toBe(false);
    expect(getService()).toBe(mockService);
    expect(mygoService.host).toBe("browser");
  });

  it("selects mygoService and maps MyGo platforms to HostKind", () => {
    installFakeMyGo("darwin");
    expect(inDesktopHost()).toBe(true);
    expect(getService()).toBe(mygoService);
    expect(mygoService.host).toBe("darwin");

    installFakeMyGo("win32");
    expect(mygoService.host).toBe("windows");

    installFakeMyGo("linux");
    expect(mygoService.host).toBe("linux");
  });
});

describe("mygoService window and event bindings", () => {
  it("routes window controls and host actions through currentWindow and Service", async () => {
    const fake = installFakeMyGo("darwin");

    await mygoService.minimiseWindow();
    expect(fake.minimize).toHaveBeenCalledTimes(1);

    await mygoService.hideWindow();
    await mygoService.quitApp();
    await mygoService.openUrl("https://example.com");

    expect(fake.calls).toEqual([
      { method: "Service.HideWindow", args: [] },
      { method: "Service.QuitApp", args: [] },
      { method: "Service.OpenURL", args: ["https://example.com"] },
    ]);
  });

  it("subscribes to close/quit/batch/files-dropped events with direct payloads", () => {
    const fake = installFakeMyGo("darwin");
    const onClose = vi.fn();
    const onQuit = vi.fn();
    const onBatch = vi.fn();
    const onDrop = vi.fn();

    const offClose = mygoService.onCloseRequested(onClose);
    const offQuit = mygoService.onQuitRequested(onQuit);
    const offBatch = mygoService.engine!.onBatchChanged(onBatch);
    const offDrop = mygoService.engine!.onFilesDropped(onDrop);

    expect(fake.calls).toContainEqual({ method: "Service.CloseHandlerReady", args: [] });

    fake.emit("tacet:close-requested");
    fake.emit("tacet:quit-requested");
    const sampleBatch = { id: "b1", kind: "batch", phase: "running", total: 1, counts: {}, delivered: 0, exit_code: 0, files: [] } as EngineBatch;
    fake.emit("tacet:batch-changed", sampleBatch);
    fake.emit("tacet:files-dropped", ["/tmp/a.txt"]);

    expect(onClose).toHaveBeenCalledTimes(1);
    expect(onQuit).toHaveBeenCalledTimes(1);
    expect(onBatch).toHaveBeenCalledWith(sampleBatch);
    expect(onDrop).toHaveBeenCalledWith(["/tmp/a.txt"]);

    offClose();
    offQuit();
    offBatch();
    offDrop();

    fake.emit("tacet:close-requested");
    fake.emit("tacet:quit-requested");
    fake.emit("tacet:batch-changed", sampleBatch);
    fake.emit("tacet:files-dropped", ["/tmp/b.txt"]);

    expect(onClose).toHaveBeenCalledTimes(1);
    expect(onQuit).toHaveBeenCalledTimes(1);
    expect(onBatch).toHaveBeenCalledTimes(1);
    expect(onDrop).toHaveBeenCalledTimes(1);
  });
});

describe("RasterPage pageUrl", () => {
  it("keeps relative path outside MyGo", () => {
    expect(pageUrl("abc123")).toBe("/tacet-preview/abc123.png");
  });

  it("prefixes mygo origin in dev mode under MyGo on localhost", () => {
    installFakeMyGo("darwin");
    expect(pageUrl("abc123")).toBe("mygo://localhost/tacet-preview/abc123.png");

    installFakeMyGo("win32");
    expect(pageUrl("abc123")).toBe("http://mygo.localhost/tacet-preview/abc123.png");
  });
});
