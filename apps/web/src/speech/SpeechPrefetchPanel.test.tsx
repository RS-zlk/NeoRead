// @vitest-environment jsdom
import { act, createRef } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  api,
  RequestError,
  type SpeechConfig,
  type SpeechPrefetchStatus,
} from "@neoread/api";
import type { Document, PDFBlock, ReaderAdapter, TranslationBlock } from "@neoread/core";
import { ReadAloud, type ReadAloudHandle } from "./ReadAloud";
import { SpeechPrefetchDialog, SpeechPrefetchPanel } from "./SpeechPrefetchPanel";
import { deferred, mockClips } from "./test-helpers";

const savedConfig: SpeechConfig = {
  provider: "fish",
  baseUrl: "https://api.fish.audio",
  model: "s3-pro",
  voice: "voice-1",
  hasKey: true,
  revision: "rev-1",
  recent: [{ id: "voice-1", name: "中文女声" }],
};

const sampleBlocks: PDFBlock[] = [
  {
    id: "b1",
    page: 1,
    label: "text",
    text: "First paragraph.",
    bounds: { x: 0, y: 0, width: 1, height: 0.1 },
  },
  {
    id: "b2",
    page: 1,
    label: "text",
    text: "Second paragraph.",
    bounds: { x: 0, y: 0.2, width: 1, height: 0.1 },
  },
];

const sampleTranslations: TranslationBlock[] = [
  {
    blockId: "b1",
    sourceHash: "hash-b1",
    status: "complete",
    sentences: [{ source: "First paragraph.", target: "第一段译文。" }],
  },
  {
    blockId: "b2",
    sourceHash: "hash-b2",
    status: "pending",
    sentences: [{ source: "Second paragraph.", target: "" }],
  },
];

let host: HTMLDivElement;
let root: Root;

const findButton = (label: string) =>
  [...document.querySelectorAll("button")].find(
    (btn) =>
      btn.getAttribute("aria-label") === label ||
      btn.textContent?.trim().includes(label),
  );

beforeEach(() => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.stubGlobal("PointerEvent", MouseEvent);
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);

  vi.spyOn(api, "speechConfig").mockResolvedValue(savedConfig);
  vi.spyOn(api, "blocks").mockResolvedValue(sampleBlocks);
  vi.spyOn(api, "translations").mockResolvedValue(sampleTranslations);
  vi.spyOn(api, "speechPrefetchStatus").mockResolvedValue({
    documentId: "doc-1",
    state: "idle",
    total: 0,
    completed: 0,
    cached: 0,
    synthesized: 0,
    failed: 0,
    totalChars: 0,
    cacheFiles: 0,
    cacheBytes: 0,
  });
  vi.spyOn(api, "checkSpeechCache").mockResolvedValue({
    total: 1,
    cached: 0,
    missing: 1,
    missingChars: 6,
    cacheFiles: 0,
    cacheBytes: 0,
  });
  vi.spyOn(api, "startSpeechPrefetch").mockResolvedValue({
    documentId: "doc-1",
    state: "running",
    scope: "translation",
    total: 1,
    completed: 0,
    cached: 0,
    synthesized: 0,
    failed: 0,
    totalChars: 6,
    cacheFiles: 0,
    cacheBytes: 0,
  });
  vi.spyOn(api, "cancelSpeechPrefetch").mockResolvedValue({
    documentId: "doc-1",
    state: "canceled",
    scope: "translation",
    total: 1,
    completed: 0,
    cached: 0,
    synthesized: 0,
    failed: 0,
    totalChars: 6,
    cacheFiles: 0,
    cacheBytes: 0,
  });
  vi.spyOn(api, "clearSpeechCache").mockResolvedValue({
    removedFiles: 2,
    removedBytes: 4096,
  });
});

afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it("defaults to translation scope, checks local cache, and starts/cancels prefetch", async () => {
  const onStatusChange = vi.fn<(status: SpeechPrefetchStatus) => void>();
  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-1"
        config={savedConfig}
        onStatusChange={onStatusChange}
      />,
    ),
  );
  await act(async () => Promise.resolve());

  expect(api.checkSpeechCache).toHaveBeenCalledWith(
    "doc-1",
    { revision: "rev-1", texts: ["第一段译文。"] },
    expect.any(AbortSignal),
  );
  expect(host.textContent).toContain("译文（默认）");
  expect(host.textContent).toContain("中文女声");
  expect(host.textContent).toContain("另有 1 段尚未翻译");

  const startBtn = findButton("开始预下载")!;
  expect(startBtn).toBeDefined();
  expect(startBtn.disabled).toBe(false);
  await act(async () => startBtn.click());

  expect(api.startSpeechPrefetch).toHaveBeenCalledWith("doc-1", {
    revision: "rev-1",
    scope: "translation",
    completeDocument: false,
    texts: ["第一段译文。"],
  });
  expect(host.textContent).toContain("正在预下载…");
  // Clear button must stay disabled while running and contain no live digits.
  const clearWhileRunning = findButton("清空缓存")!;
  expect(clearWhileRunning.disabled).toBe(true);
  expect(clearWhileRunning.textContent?.trim()).toBe("清空缓存");
  expect(onStatusChange).toHaveBeenCalledWith(
    expect.objectContaining({ state: "running" }),
  );

  const cancelBtn = findButton("取消预下载")!;
  await act(async () => cancelBtn.click());
  expect(api.cancelSpeechPrefetch).toHaveBeenCalledWith("doc-1");
  expect(host.textContent).toContain("上次预下载已取消");
});

it("disables download when everything is cached and clears cache cleanly", async () => {
  vi.mocked(api.checkSpeechCache).mockResolvedValue({
    total: 1,
    cached: 1,
    missing: 0,
    missingChars: 0,
    cacheFiles: 3,
    cacheBytes: 3072,
  });
  await act(async () =>
    root.render(<SpeechPrefetchPanel documentId="doc-1" config={savedConfig} />),
  );
  await act(async () => Promise.resolve());

  expect(host.textContent).toContain("已全部缓存");
  expect(host.textContent).toContain("1 / 1");
  expect(host.textContent).toContain("已缓存 3 句 · 3.0 KB");
  const doneBtn = findButton("已全部缓存")!;
  expect(doneBtn.disabled).toBe(true);

  const clearBtn = findButton("清空缓存")!;
  expect(clearBtn).toBeDefined();
  expect(clearBtn.disabled).toBe(false);
  await act(async () => clearBtn.click());
  expect(api.clearSpeechCache).toHaveBeenCalledWith("doc-1");
});

it("allows switching scope to both and re-checks cache for combined texts", async () => {
  const onScopeChange = vi.fn();
  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-1"
        config={savedConfig}
        scope="both"
        onScopeChange={onScopeChange}
      />,
    ),
  );
  await act(async () => Promise.resolve());

  expect(api.checkSpeechCache).toHaveBeenCalledWith(
    "doc-1",
    {
      revision: "rev-1",
      texts: ["第一段译文。", "First paragraph.", "Second paragraph."],
    },
    expect.any(AbortSignal),
  );
});

it("handles unconfigured speech in library dialog with inline settings without preview button", async () => {
  vi.mocked(api.speechConfig).mockResolvedValue({
    provider: "fish",
    baseUrl: "https://api.fish.audio",
    model: "s3-pro",
    voice: "",
    hasKey: false,
    revision: "",
  });
  const doc = {
    id: "doc-lib",
    type: "pdf",
    title: "Attention Is All You Need",
  } as Document;
  const onClose = vi.fn();
  await act(async () =>
    root.render(<SpeechPrefetchDialog document={doc} onClose={onClose} />),
  );
  await act(async () => Promise.resolve());

  expect(document.body.textContent).toContain("尚未完成朗读服务配置");
  expect(findButton("开始预下载")?.disabled).toBe(true);
  await act(async () => findButton("朗读设置")!.click());
  expect(findButton("保存")).toBeDefined();
  expect(findButton("保存并试听")).toBeUndefined();
});

it("notifies parent on 409 config conflict and never cancels backend job on unmount", async () => {
  const onConfigConflict = vi.fn();
  vi.mocked(api.checkSpeechCache).mockRejectedValueOnce(
    new RequestError("请重新打开并确认朗读设置", undefined, undefined, 409),
  );
  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-1"
        config={savedConfig}
        onConfigConflict={onConfigConflict}
      />,
    ),
  );
  await act(async () => Promise.resolve());

  expect(onConfigConflict).toHaveBeenCalledOnce();
  await act(async () => root.unmount());
  expect(api.cancelSpeechPrefetch).not.toHaveBeenCalled();
});

it("does not trigger config conflict on speech_cache_clearing 409 and ignores stale idle status after start", async () => {
  const onConfigConflict = vi.fn();
  const slowInitial = deferred<SpeechPrefetchStatus>();
  vi.mocked(api.speechPrefetchStatus).mockReturnValueOnce(slowInitial.promise);

  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-1"
        config={savedConfig}
        onConfigConflict={onConfigConflict}
      />,
    ),
  );
  await act(async () => Promise.resolve());

  // Start before the initial status GET resolves.
  await act(async () => findButton("开始预下载")!.click());
  expect(host.textContent).toContain("正在预下载…");

  // Late initial "idle" response must not overwrite active "running" status.
  await act(async () => {
    slowInitial.resolve({
      documentId: "doc-1",
      state: "idle",
      total: 0,
      completed: 0,
      cached: 0,
      synthesized: 0,
      failed: 0,
      totalChars: 0,
      cacheFiles: 0,
      cacheBytes: 0,
    });
    await slowInitial.promise;
  });
  expect(host.textContent).toContain("正在预下载…");

  // Cancel and simulate speech_cache_clearing 409 on next start.
  await act(async () => findButton("取消预下载")!.click());
  vi.mocked(api.startSpeechPrefetch).mockRejectedValueOnce(
    new RequestError("语音缓存正在清理，请重试", "speech_cache_clearing", undefined, 409),
  );
  await act(async () => findButton("开始预下载")!.click());
  expect(onConfigConflict).not.toHaveBeenCalled();
  expect(host.textContent).toContain("语音缓存正在清理");
});

it("syncs inline library settings save across mounted ReadAloud tabs and rebuilds draft on 409 change", async () => {
  const clips = mockClips();
  const handle = createRef<ReadAloudHandle>();
  const reader = {
    getSpeechPage: async () => [{ blockId: "b1", text: "第一句。第二句。" }],
    getPageCount: () => 1,
  } as unknown as ReaderAdapter;
  const updatedVoice: SpeechConfig = {
    ...savedConfig,
    voice: "voice-2",
    revision: "rev-2",
    recent: [{ id: "voice-2", name: "" }, { id: "voice-1", name: "中文女声" }],
  };
  vi.spyOn(api, "synthesizeSpeech").mockResolvedValue(new Blob(["audio"]));
  vi.spyOn(api, "saveSpeechConfig").mockResolvedValueOnce(updatedVoice);
  const doc = {
    id: "doc-lib",
    type: "pdf",
    title: "Paper",
  } as Document;

  await act(async () =>
    root.render(
      <>
        <ReadAloud ref={handle} pdf page={1} highlight reader={reader} />
        <SpeechPrefetchDialog document={doc} onClose={() => {}} />
      </>,
    ),
  );
  await act(async () => Promise.resolve());

  // Start ReadAloud in tab A on rev-1 (plays sentence 1 and prefetches sentence 2).
  await act(async () =>
    handle.current!.read({ side: "source", page: 1, blockId: "b1" }),
  );
  expect(clips).toHaveLength(1);
  expect(api.synthesizeSpeech).toHaveBeenCalledWith(
    { text: "第一句。", revision: "rev-1" },
    expect.any(AbortSignal),
  );

  // Open inline settings in library dialog, change voice, and save via shared save.
  const dialog = document.querySelector('[role="dialog"]')!;
  const dialogBtn = (label: string) =>
    [...dialog.querySelectorAll("button")].find(
      (btn) =>
        btn.getAttribute("aria-label") === label ||
        btn.textContent?.trim().includes(label),
    )!;
  await act(async () => dialogBtn("朗读设置").click());
  const voiceInput = dialog.querySelector<HTMLInputElement>(
    'input[aria-label="音色 ID"]',
  )!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(
      HTMLInputElement.prototype,
      "value",
    )!.set!.call(voiceInput, "voice-2");
    voiceInput.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await act(async () => dialogBtn("保存").click());
  await act(async () => Promise.resolve());

  // Tab A must immediately re-prefetch sentence 2 using rev-2 without waiting for 409.
  expect(api.synthesizeSpeech).toHaveBeenLastCalledWith(
    { text: "第二句。", revision: "rev-2" },
    expect.any(AbortSignal),
  );

  // Now simulate external revision bump to rev-3 while saving inline -> draft rebuilds on rev-3.
  const externalRev3: SpeechConfig = {
    ...updatedVoice,
    voice: "voice-3",
    revision: "rev-3",
  };
  await act(async () => dialogBtn("朗读设置").click());
  vi.mocked(api.saveSpeechConfig).mockRejectedValueOnce(
    new RequestError("朗读设置已更改，请重新打开", "speech_config_conflict", undefined, 409),
  );
  vi.mocked(api.speechConfig).mockResolvedValueOnce(externalRev3);
  await act(async () => dialogBtn("保存").click());
  await act(async () => Promise.resolve());

  expect(dialog.textContent).toContain("朗读设置已更新，请确认后重新保存。");
  // Next save uses the rebuilt rev-3 draft rather than stale rev-2.
  vi.mocked(api.saveSpeechConfig).mockResolvedValueOnce({
    ...externalRev3,
    revision: "rev-4",
  });
  await act(async () => dialogBtn("保存").click());
  expect(api.saveSpeechConfig).toHaveBeenLastCalledWith(
    expect.objectContaining({ revision: "rev-3", voice: "voice-3" }),
  );
});

it("recovers inline library settings save when response is dropped after server commit", async () => {
  const doc = {
    id: "doc-drop",
    type: "pdf",
    title: "Dropped Response Paper",
  } as Document;
  const committed: SpeechConfig = {
    ...savedConfig,
    voice: "voice-recovered",
    revision: "rev-recovered",
    recent: [{ id: "voice-recovered", name: "恢复音色" }],
  };
  vi.spyOn(api, "saveSpeechConfig").mockRejectedValueOnce(
    new Error("Failed to fetch"),
  );
  vi.mocked(api.speechConfig)
    .mockResolvedValueOnce(savedConfig)
    .mockResolvedValueOnce(committed);

  await act(async () =>
    root.render(<SpeechPrefetchDialog document={doc} onClose={() => {}} />),
  );
  await act(async () => Promise.resolve());

  const dialog = document.querySelector('[role="dialog"]')!;
  const dialogBtn = (label: string) =>
    [...dialog.querySelectorAll("button")].find(
      (btn) =>
        btn.getAttribute("aria-label") === label ||
        btn.textContent?.trim().includes(label),
    )!;
  await act(async () => dialogBtn("朗读设置").click());
  const voiceInput = dialog.querySelector<HTMLInputElement>(
    'input[aria-label="音色 ID"]',
  )!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(
      HTMLInputElement.prototype,
      "value",
    )!.set!.call(voiceInput, "voice-recovered");
    voiceInput.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await act(async () => dialogBtn("保存").click());
  await act(async () => Promise.resolve());

  expect(dialog.textContent).toContain("朗读设置已更新，请确认后重新保存。");
  // Draft must be rebuilt on the committed server revision/voice so the user can confirm.
  expect(
    dialog.querySelector<HTMLInputElement>('input[aria-label="音色 ID"]')?.value,
  ).toBe("voice-recovered");

  // If both PUT and verification GET fail, surface unconfirmed error and exit inline editor.
  vi.mocked(api.saveSpeechConfig).mockRejectedValueOnce(
    new Error("Failed to fetch"),
  );
  vi.mocked(api.speechConfig).mockRejectedValueOnce(
    new Error("offline"),
  );
  await act(async () => dialogBtn("保存").click());
  await act(async () => Promise.resolve());
  expect(dialog.textContent).toContain("无法确认朗读设置，请重试。");
  expect(dialog.querySelector('input[aria-label="音色 ID"]')).toBeNull();
});

it("reports trailing unparsed pages and unknown total pages honestly, and shows live running cache size", async () => {
  vi.mocked(api.checkSpeechCache).mockResolvedValue({
    total: 2,
    cached: 2,
    missing: 0,
    missingChars: 0,
    cacheFiles: 0,
    cacheBytes: 0,
  });
  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-1"
        config={savedConfig}
        scope="source"
        pagesTotal={10}
      />,
    ),
  );
  await act(async () => Promise.resolve());
  expect(host.textContent).toContain("已解析部分已缓存");
  expect(host.textContent).toContain("2 / 2");
  expect(host.textContent).toContain("检测到 9 页未解析");
  expect(findButton("已解析部分已缓存")?.disabled).toBe(true);

  // Unknown total pages in library must also avoid over-claiming full-doc coverage.
  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-1"
        config={savedConfig}
        scope="source"
      />,
    ),
  );
  await act(async () => Promise.resolve());
  expect(host.textContent).toContain("未获取文档总页数");
  expect(findButton("已解析部分已缓存")?.disabled).toBe(true);

  // Reflow mode with partial parsing must warn to wait for parsing and not claim full cache.
  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-1"
        config={savedConfig}
        scope="source"
        reflow
        pagesTotal={10}
      />,
    ),
  );
  await act(async () => Promise.resolve());
  expect(host.textContent).toContain("重排模式需等待页面解析完成");
  expect(findButton("已解析部分已缓存")?.disabled).toBe(true);

  // Unknown total pages with an interior gap must surface both missing count and unknown total.
  vi.mocked(api.blocks).mockResolvedValueOnce([
    { ...sampleBlocks[0], page: 1 },
    { ...sampleBlocks[1], page: 3 },
  ]);
  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-gap"
        config={savedConfig}
        scope="source"
      />,
    ),
  );
  await act(async () => Promise.resolve());
  expect(host.textContent).toContain("至少检测到 1 页未解析（文档总页数未获取）");

  // Residual/corrupt cache files with 0 valid clips must still expose a cleanup button.
  vi.mocked(api.checkSpeechCache).mockResolvedValueOnce({
    total: 2,
    cached: 0,
    missing: 2,
    missingChars: 20,
    cacheFiles: 0,
    cacheBytes: 0,
    diskBytes: 512,
    residualFiles: 1,
  });
  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-residual"
        config={savedConfig}
        scope="source"
        pagesTotal={1}
      />,
    ),
  );
  await act(async () => Promise.resolve());
  expect(host.textContent).toContain("残留缓存 · 512 B");
  expect(findButton("清理残留")?.disabled).toBe(false);

  // While running, prefer status cacheFiles/cacheBytes over stale check (0),
  // keep numbers in the dedicated summary row (tabular-nums), and disable Clear.
  vi.mocked(api.checkSpeechCache).mockResolvedValueOnce({
    total: 2,
    cached: 0,
    missing: 2,
    missingChars: 20,
    cacheFiles: 0,
    cacheBytes: 0,
    diskBytes: 0,
  });
  vi.mocked(api.startSpeechPrefetch).mockResolvedValueOnce({
    documentId: "doc-1",
    state: "running",
    scope: "source",
    total: 2,
    completed: 1,
    cached: 0,
    synthesized: 1,
    failed: 0,
    totalChars: 20,
    cacheFiles: 1,
    cacheBytes: 2048,
    diskBytes: 2048,
  });
  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-1"
        config={savedConfig}
        scope="source"
        pagesTotal={1}
      />,
    ),
  );
  await act(async () => Promise.resolve());
  await act(async () => findButton("开始预下载")!.click());
  const summaryRow = host.querySelector("[data-speech-cache-summary]")!;
  expect(summaryRow.textContent).toContain("已缓存 1 句 · 2.0 KB");
  expect(findButton("清空缓存")?.disabled).toBe(true);
});

it("renders compact progress bar without noisy filler text and supports per-voice audition without saving", async () => {
  const clips = mockClips();
  const qwenConfig: SpeechConfig = {
    provider: "openai",
    baseUrl: "http://127.0.0.1:8000/v1",
    model: "qwen3-tts-0.6b",
    voice: "Vivian",
    hasKey: false,
    revision: "rev-qwen",
  };
  vi.spyOn(api, "speechModels").mockResolvedValue({
    models: [{ id: "qwen3-tts-0.6b" }],
  });
  vi.spyOn(api, "speechVoices").mockResolvedValue({
    voices: [
      { id: "Vivian", name: "Vivian" },
      { id: "Ryan", name: "Ryan" },
    ],
  });
  const saveSpy = vi.spyOn(api, "saveSpeechConfig");
  const previewSpy = vi
    .spyOn(api, "previewSpeech")
    .mockResolvedValue(new Blob(["ID3-preview"]));
  vi.mocked(api.speechConfig).mockResolvedValue(qwenConfig);
  vi.mocked(api.checkSpeechCache).mockResolvedValue({
    total: 10,
    cached: 4,
    missing: 6,
    missingChars: 120,
    cacheFiles: 4,
    cacheBytes: 4096,
  });

  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-qwen"
        config={qwenConfig}
        allowInlineSettings
      />,
    ),
  );
  await act(async () => Promise.resolve());

  // Compact progress bar without verbose billing/forwarding/label filler.
  const bar = host.querySelector("[data-speech-coverage-bar]")!;
  expect(bar.textContent).toContain("4 / 10");
  expect(bar.textContent).toContain("待下载 6 句");
  expect(bar.textContent).toContain("约 120 字");
  expect(host.textContent).not.toContain("请求经本机地址转发");
  expect(host.textContent).not.toContain("可能产生费用");

  // Open inline settings -> open server voices popover -> audition Ryan without saving!
  await act(async () => findButton("朗读设置")!.click());
  await act(async () => Promise.resolve());
  expect(host.textContent).not.toContain("请求经本机地址转发");

  const voicesTrigger = host.querySelector<HTMLButtonElement>(
    '[aria-label="服务音色"]',
  )!;
  expect(voicesTrigger).not.toBeNull();
  await act(async () => voicesTrigger.click());
  await act(async () => Promise.resolve());

  const previewRyanBtn = findButton("试听 Ryan")!;
  expect(previewRyanBtn).toBeDefined();
  await act(async () => previewRyanBtn.click());
  await act(async () => Promise.resolve());

  expect(previewSpy).toHaveBeenCalledWith(
    {
      provider: "openai",
      baseUrl: "http://127.0.0.1:8000/v1",
      model: "qwen3-tts-0.6b",
      voice: "Ryan",
      revision: "rev-qwen",
      text: "Hello, this is a voice preview.",
    },
    expect.any(AbortSignal),
  );
  expect(saveSpy).not.toHaveBeenCalled();
  expect(clips).toHaveLength(1);
  // Popover stays open so user can audition more voices, and clicking stop halts audio.
  expect(findButton("停止试听 Ryan")).toBeDefined();
  await act(async () => findButton("停止试听 Ryan")!.click());
  expect(clips[0].paused).toBe(true);

  // Clicking the voice row selects Ryan into the input; inline preview button auditions it too.
  const ryanOption = [...document.querySelectorAll('[role="option"]')].find(
    (el) => el.textContent?.trim() === "Ryan",
  ) as HTMLElement;
  await act(async () => ryanOption.click());
  expect(
    host.querySelector<HTMLInputElement>('input[aria-label="音色 ID"]')?.value,
  ).toBe("Ryan");
  await act(async () => findButton("试听当前音色")!.click());
  await act(async () => Promise.resolve());
  expect(previewSpy).toHaveBeenCalledTimes(2);
  expect(saveSpy).not.toHaveBeenCalled();
});

it("allows choosing another saved provider per document without modifying global speech config", async () => {
  const multiProviderConfig: SpeechConfig = {
    provider: "openai",
    baseUrl: "http://127.0.0.1:8000/v1",
    model: "qwen3-tts-0.6b",
    voice: "Vivian",
    hasKey: false,
    revision: "rev-multi",
    profiles: {
      fish: {
        provider: "fish",
        baseUrl: "https://api.fish.audio",
        model: "s3-pro",
        voice: "fish-voice-1",
        hasKey: true,
        revision: "rev-fish-old",
        recent: [{ id: "fish-voice-1", name: "Fish 女声" }],
      },
    },
  };
  const saveSpy = vi.spyOn(api, "saveSpeechConfig");

  await act(async () =>
    root.render(
      <SpeechPrefetchPanel
        documentId="doc-multi"
        config={multiProviderConfig}
      />,
    ),
  );
  await act(async () => Promise.resolve());

  // Default check uses active provider (omits provider override).
  expect(api.checkSpeechCache).toHaveBeenLastCalledWith(
    "doc-multi",
    { revision: "rev-multi", texts: ["第一段译文。"] },
    expect.any(AbortSignal),
  );

  // Open source selector and switch to Fish Audio.
  const sourceTrigger = host.querySelector<HTMLElement>(
    '[aria-label="合成来源"]',
  )!;
  expect(sourceTrigger).not.toBeNull();
  await act(async () => sourceTrigger.click());
  const fishOption = [...document.querySelectorAll('[role="option"]')].find(
    (el) => el.textContent?.includes("Fish Audio"),
  ) as HTMLElement;
  expect(fishOption).toBeDefined();
  await act(async () => {
    fishOption.dispatchEvent(new MouseEvent("pointerdown", { bubbles: true }));
    fishOption.click();
  });
  await act(async () => Promise.resolve());

  // Cache check and start request now carry provider: "fish" without calling saveSpeechConfig.
  expect(api.checkSpeechCache).toHaveBeenLastCalledWith(
    "doc-multi",
    { revision: "rev-multi", provider: "fish", texts: ["第一段译文。"] },
    expect.any(AbortSignal),
  );
  await act(async () => findButton("开始预下载")!.click());
  expect(api.startSpeechPrefetch).toHaveBeenLastCalledWith("doc-multi", {
    revision: "rev-multi",
    scope: "translation",
    provider: "fish",
    completeDocument: false,
    texts: ["第一段译文。"],
  });
  expect(saveSpy).not.toHaveBeenCalled();
});

it("keeps ReadAloud and reopened panel consistent across rapid close/reopen with out-of-order responses", async () => {
  const handle = createRef<ReadAloudHandle>();
  const reader = {
    getSpeechPage: async () => [{ blockId: "b1", text: "第一句。" }],
    getPageCount: () => 1,
  } as unknown as ReaderAdapter;

  const runningStatus: SpeechPrefetchStatus = {
    documentId: "doc-sync",
    state: "running",
    scope: "translation",
    total: 5,
    completed: 1,
    cached: 0,
    synthesized: 1,
    failed: 0,
    totalChars: 25,
    cacheFiles: 1,
    cacheBytes: 1024,
    diskBytes: 1024,
  };
  const idleStatus: SpeechPrefetchStatus = {
    documentId: "doc-sync",
    state: "idle",
    total: 0,
    completed: 0,
    cached: 0,
    synthesized: 0,
    failed: 0,
    totalChars: 0,
    cacheFiles: 0,
    cacheBytes: 0,
    diskBytes: 0,
  };
  const canceledStatus: SpeechPrefetchStatus = {
    ...runningStatus,
    state: "canceled",
  };

  let serverState: SpeechPrefetchStatus = idleStatus;
  const slowInitial = deferred<SpeechPrefetchStatus>();
  let initialPending = true;
  vi.mocked(api.speechPrefetchStatus).mockImplementation(() => {
    if (initialPending) {
      initialPending = false;
      return slowInitial.promise;
    }
    return Promise.resolve(serverState);
  });

  // Cycle 1: Start -> immediate close -> reopen while POST is still in flight ->
  // panel #2 initially sees idle, then panel #1's start settles and refreshes server running state into panel #2.
  const firstStart = deferred<SpeechPrefetchStatus>();
  vi.mocked(api.startSpeechPrefetch).mockReturnValueOnce(firstStart.promise);

  await act(async () =>
    root.render(
      <ReadAloud
        ref={handle}
        pdf
        documentId="doc-sync"
        page={1}
        highlight
        reader={reader}
      />,
    ),
  );
  await act(async () => findButton("朗读")!.click());
  await act(async () => Promise.resolve());

  const trigger = findButton("预下载语音")!;
  await act(async () => trigger.click());
  await act(async () => Promise.resolve());
  await act(async () => {
    findButton("开始预下载")!.click();
    trigger.click();
  });

  // Reopen panel #2 while firstStart is still pending (server still idle).
  await act(async () => trigger.click());
  await act(async () => Promise.resolve());
  expect(findButton("开始预下载")).toBeDefined();

  // Now firstStart completes on server; unmounted panel #1 triggers ordered refresh ->
  // both toolbar and currently open panel #2 switch to running (with Cancel button).
  serverState = runningStatus;
  await act(async () => {
    firstStart.resolve(runningStatus);
    await firstStart.promise;
  });
  await act(async () => Promise.resolve());
  expect(trigger.getAttribute("title")).toBe("预下载中（1/5）");
  expect(findButton("取消预下载")).toBeDefined();

  // Cycle 2: Click cancel in panel #2 and close immediately; reopen panel #3 and start a new job
  // while old cancel response is still delayed; new start resolves first, old cancel resolves last.
  const slowCancel = deferred<SpeechPrefetchStatus>();
  vi.mocked(api.cancelSpeechPrefetch).mockReturnValueOnce(slowCancel.promise);
  await act(async () => {
    findButton("取消预下载")!.click();
    trigger.click();
  });

  // Server has already canceled, so reopening panel #3 sees canceled and allows starting a fresh job.
  serverState = canceledStatus;
  await act(async () => trigger.click());
  await act(async () => Promise.resolve());
  const secondStart = deferred<SpeechPrefetchStatus>();
  vi.mocked(api.startSpeechPrefetch).mockReturnValueOnce(secondStart.promise);
  await act(async () => {
    findButton("开始预下载")!.click();
    trigger.click();
  });

  // Second start resolves first -> server is running.
  serverState = runningStatus;
  await act(async () => {
    secondStart.resolve(runningStatus);
    await secondStart.promise;
  });
  await act(async () => Promise.resolve());
  expect(trigger.getAttribute("title")).toBe("预下载中（1/5）");

  // Delayed old cancel resolves LAST -> must NOT overwrite running with stale canceled!
  await act(async () => {
    slowCancel.resolve(canceledStatus);
    await slowCancel.promise;
  });
  await act(async () => Promise.resolve());
  expect(trigger.getAttribute("title")).toBe("预下载中（1/5）");

  // Very late initial GET resolving last must also be ignored.
  await act(async () => {
    slowInitial.resolve(idleStatus);
    await slowInitial.promise;
  });
  expect(trigger.getAttribute("title")).toBe("预下载中（1/5）");
});

it("hides stale failure error after switching models and offers resume when prior sentences are reused", async () => {
  vi.mocked(api.speechPrefetchStatus).mockResolvedValue({
    documentId: "doc-1",
    state: "failed",
    scope: "translation",
    provider: "fish",
    model: "s3-pro",
    voice: "voice-1",
    total: 4,
    completed: 2,
    cached: 0,
    synthesized: 2,
    failed: 1,
    totalChars: 20,
    error: "朗读服务余额不足，请检查账户额度或切换模型",
    cacheFiles: 2,
    cacheBytes: 2048,
  });
  vi.mocked(api.checkSpeechCache).mockResolvedValue({
    total: 4,
    cached: 2,
    missing: 2,
    missingChars: 10,
    cacheFiles: 2,
    cacheBytes: 2048,
  });

  await act(async () =>
    root.render(<SpeechPrefetchPanel documentId="doc-1" config={savedConfig} />),
  );
  await act(async () => Promise.resolve());
  expect(host.textContent).toContain("朗读服务余额不足");
  expect(findButton("继续预下载")).toBeDefined();

  // Switch model from s3-pro -> s3-pro-free (same provider/voice): stale s3-pro error disappears,
  // progress remains 2 / 4, and button stays "继续预下载".
  const switched: SpeechConfig = {
    ...savedConfig,
    model: "s3-pro-free",
    revision: "rev-2",
  };
  await act(async () =>
    root.render(<SpeechPrefetchPanel documentId="doc-1" config={switched} />),
  );
  await act(async () => Promise.resolve());
  expect(host.textContent).not.toContain("朗读服务余额不足");
  expect(host.textContent).toContain("2 / 4");
  expect(findButton("继续预下载")).toBeDefined();
});

it("defaults prefetch source and speech settings to the document's running or cached provider", async () => {
  const multiConfig: SpeechConfig = {
    ...savedConfig,
    provider: "fish",
    profiles: {
      openai: {
        provider: "openai",
        baseUrl: "http://127.0.0.1:8000/v1",
        model: "qwen3-tts-0.6b",
        voice: "Vivian",
        hasKey: false,
        revision: "rev-1",
      },
    },
  };
  vi.mocked(api.speechConfig).mockResolvedValue(multiConfig);
  vi.mocked(api.speechPrefetchStatus).mockResolvedValue({
    documentId: "doc-1",
    state: "idle",
    scope: "translation",
    provider: "openai",
    model: "qwen3-tts-0.6b",
    voice: "Vivian",
    total: 0,
    completed: 0,
    cached: 0,
    synthesized: 0,
    failed: 0,
    totalChars: 0,
    cacheFiles: 1,
    cacheBytes: 2048,
  });
  vi.mocked(api.checkSpeechCache).mockResolvedValue({
    total: 1,
    cached: 1,
    missing: 0,
    missingChars: 0,
    cacheFiles: 1,
    cacheBytes: 2048,
  });

  // 1. SpeechPrefetchPanel defaults its source to the document's cached provider (openai)
  // and checks cache with provider: "openai".
  await act(async () =>
    root.render(
      <SpeechPrefetchPanel documentId="doc-1" config={multiConfig} />,
    ),
  );
  await act(async () => Promise.resolve());
  await act(async () => Promise.resolve());

  expect(api.checkSpeechCache).toHaveBeenLastCalledWith(
    "doc-1",
    { revision: "rev-1", provider: "openai", texts: ["第一段译文。"] },
    expect.any(AbortSignal),
  );
  expect(host.textContent).toContain("OpenAI 兼容 · Vivian");
  expect(host.textContent).toContain("已全部缓存");

  // 2. ReadAloud toolbar settings opens directly on openai (the document's cached/running source)
  // instead of global fish.
  const reader = {
    getSpeechPage: vi.fn().mockResolvedValue([]),
    getPageCount: () => 1,
  } as unknown as ReaderAdapter;
  const ref = createRef<ReadAloudHandle>();
  await act(async () =>
    root.render(
      <ReadAloud
        ref={ref}
        active
        pdf
        documentId="doc-1"
        reader={reader}
        page={1}
        highlight
      />,
    ),
  );
  await act(async () => findButton("朗读")!.click());
  await act(async () => Promise.resolve());
  await act(async () => Promise.resolve());

  const settingsBtn = findButton("朗读设置")!;
  await act(async () => settingsBtn.click());
  await act(async () => Promise.resolve());

  const urlInput = document.querySelector<HTMLInputElement>(
    'input[value="http://127.0.0.1:8000/v1"]',
  );
  expect(urlInput).not.toBeNull();
});
