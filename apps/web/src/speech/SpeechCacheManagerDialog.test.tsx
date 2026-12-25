// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  api,
  type SpeechCacheLibrarySummary,
  type SpeechConfig,
} from "@neoread/api";
import { resetSpeechCacheStoreForTest } from "./cache-store";
import {
  addPlayingSpeechDocument,
  removePlayingSpeechDocument,
} from "./config-store";
import { SpeechCacheManagerDialog } from "./SpeechCacheManagerDialog";

const qwenConfig: SpeechConfig = {
  provider: "openai",
  baseUrl: "http://127.0.0.1:8000/v1",
  model: "qwen3-tts-0.6b",
  voice: "Vivian",
  hasKey: false,
  revision: "rev-1",
};

const now = Date.now();
const daysAgo = (days: number) =>
  new Date(now - days * 24 * 60 * 60 * 1000).toISOString();

const sampleSummary: SpeechCacheLibrarySummary = {
  activeConfigKey: "cfg-vivian",
  activeProvider: "openai",
  activeModel: "qwen3-tts-0.6b",
  activeVoice: "Vivian",
  totalDocuments: 4,
  totalFiles: 120,
  totalBytes: 4 * 1024 * 1024,
  documents: [
    {
      documentId: "doc-stale",
      title: "Old Transformer Paper",
      library: "papers",
      type: "pdf",
      readyForActiveConfig: true,
      readyAnyConfig: true,
      readyProvider: "openai",
      readyModel: "qwen3-tts-0.6b",
      readyVoice: "Vivian",
      readyScopes: ["translation"],
      readyCompletedAt: daysAgo(400),
      unverified: false,
      running: false,
      cacheFiles: 50,
      cacheBytes: 2 * 1024 * 1024,
      diskBytes: 2 * 1024 * 1024,
      lastOpenedAt: daysAgo(400),
      lastActivityAt: daysAgo(400),
      entries: [
        {
          configKey: "cfg-vivian",
          provider: "openai",
          baseUrl: "http://127.0.0.1:8000/v1",
          model: "qwen3-tts-0.6b",
          voice: "Vivian",
          scope: "translation",
          complete: true,
          verified: true,
          matchesActiveConfig: true,
          sentenceCount: 50,
          presentFiles: 50,
          bytes: 2 * 1024 * 1024,
          completedAt: daysAgo(400),
        },
        {
          configKey: "cfg-ryan",
          provider: "openai",
          baseUrl: "http://127.0.0.1:8000/v1",
          model: "qwen3-tts-0.6b",
          voice: "Ryan",
          scope: "source",
          complete: true,
          verified: true,
          matchesActiveConfig: false,
          sentenceCount: 30,
          presentFiles: 30,
          bytes: 1024 * 1024,
          completedAt: daysAgo(400),
        },
      ],
    },
    {
      documentId: "doc-unknown-time",
      title: "Unknown Time Paper",
      library: "papers",
      type: "pdf",
      readyForActiveConfig: false,
      readyAnyConfig: false,
      unverified: true,
      running: false,
      cacheFiles: 20,
      cacheBytes: 512 * 1024,
      diskBytes: 512 * 1024,
      lastActivityAt: "",
      entries: [],
    },
    {
      documentId: "doc-playing",
      title: "Playing Now Paper",
      library: "papers",
      type: "pdf",
      readyForActiveConfig: true,
      readyAnyConfig: true,
      readyProvider: "openai",
      readyVoice: "Vivian",
      readyScopes: ["translation"],
      unverified: false,
      running: false,
      cacheFiles: 30,
      cacheBytes: 1024 * 1024,
      diskBytes: 1024 * 1024,
      lastOpenedAt: daysAgo(500),
      lastActivityAt: daysAgo(500),
      entries: [],
    },
    {
      documentId: "doc-downloading",
      title: "Downloading Paper",
      library: "papers",
      type: "pdf",
      readyForActiveConfig: false,
      readyAnyConfig: false,
      unverified: false,
      running: true,
      cacheFiles: 20,
      cacheBytes: 512 * 1024,
      diskBytes: 512 * 1024,
      lastOpenedAt: daysAgo(500),
      lastActivityAt: daysAgo(500),
      entries: [],
    },
  ],
};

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
  resetSpeechCacheStoreForTest();
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);

  vi.spyOn(api, "speechConfig").mockResolvedValue(qwenConfig);
  vi.spyOn(api, "speechModels").mockResolvedValue({
    models: [{ id: "qwen3-tts-0.6b" }],
  });
  vi.spyOn(api, "speechVoices").mockResolvedValue({
    voices: [{ id: "Vivian", name: "Vivian" }],
  });
  vi.spyOn(api, "speechCacheSummary").mockResolvedValue(sampleSummary);
  vi.spyOn(api, "deleteSpeechCacheBatch").mockResolvedValue({
    deletedCount: 1,
    removedFiles: 50,
    removedBytes: 2 * 1024 * 1024,
    failed: [],
  });
});

afterEach(async () => {
  removePlayingSpeechDocument("doc-playing");
  await act(async () => root.unmount());
  host.remove();
  resetSpeechCacheStoreForTest();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it("selects only stale documents with known activity time, skips playing/downloading, confirms and deletes manually", async () => {
  addPlayingSpeechDocument("doc-playing");
  await act(async () =>
    root.render(<SpeechCacheManagerDialog open onClose={() => {}} />),
  );
  await act(async () => Promise.resolve());

  const dialog = document.querySelector('[role="dialog"]')!;
  expect(dialog.textContent).toContain("共 4 篇 · 120 句 · 4.0 MB");
  expect(dialog.textContent).toContain("未核验");
  expect(dialog.textContent).toContain("朗读中");
  expect(dialog.textContent).toContain("下载中");

  // Only doc-stale qualifies for stale (>365d): unknown time, playing, and downloading must be skipped.
  const staleSelectBtn = findButton("勾选久未阅读（1）")!;
  expect(staleSelectBtn).toBeDefined();
  await act(async () => staleSelectBtn.click());

  expect(dialog.textContent).toContain("已选 1 篇（约 2.0 MB）");
  await act(async () => findButton("删除所选")!.click());

  // Confirmation step must show count, releasable size, and guarantee originals are untouched.
  expect(dialog.textContent).toContain("确认删除 1 篇论文的语音缓存（约释放 2.0 MB）？");
  expect(dialog.textContent).toContain("不影响论文原文、译文与批注");

  vi.mocked(api.deleteSpeechCacheBatch).mockResolvedValueOnce({
    deletedCount: 1,
    removedFiles: 50,
    removedBytes: 2 * 1024 * 1024,
    failed: [
      {
        documentId: "doc-playing",
        reasonCode: "playing",
        message: "正在朗读中，已跳过",
      },
    ],
  });
  await act(async () => findButton("确认删除")!.click());
  await act(async () => Promise.resolve());

  expect(api.deleteSpeechCacheBatch).toHaveBeenCalledWith({
    targets: [{ documentId: "doc-stale" }],
    playingDocumentIds: ["doc-playing"],
  });
  expect(dialog.textContent).toContain("已完成清理：成功 1 项，释放 2.0 MB。");
  expect(dialog.textContent).toContain("Playing Now Paper：正在朗读中，已跳过");
});

it("expands voice/scope entries and deletes a single entry without removing other voices", async () => {
  await act(async () =>
    root.render(<SpeechCacheManagerDialog open onClose={() => {}} />),
  );
  await act(async () => Promise.resolve());

  const expandBtn = findButton("展开 Old Transformer Paper 的音色与范围")!;
  await act(async () => expandBtn.click());

  const dialog = document.querySelector('[role="dialog"]')!;
  expect(dialog.textContent).toContain("Ryan");
  expect(dialog.textContent).toContain("其他音色完整");

  const scopedDeleteBtns = [...dialog.querySelectorAll("button")].filter((btn) =>
    btn.textContent?.includes("删除此范围"),
  );
  expect(scopedDeleteBtns).toHaveLength(2);
  await act(async () => scopedDeleteBtns[1].click());
  expect(dialog.textContent).toContain("其余音色与范围不受影响");

  await act(async () => findButton("确认删除")!.click());
  expect(api.deleteSpeechCacheBatch).toHaveBeenCalledWith({
    targets: [
      {
        documentId: "doc-stale",
        configKey: "cfg-ryan",
        scope: "source",
      },
    ],
    playingDocumentIds: [],
  });
});

it("opens directly on settings tab and saves speech settings via shared config store", async () => {
  const saved: SpeechConfig = { ...qwenConfig, voice: "Serena", revision: "rev-2" };
  vi.spyOn(api, "saveSpeechConfig").mockResolvedValueOnce(saved);

  await act(async () =>
    root.render(
      <SpeechCacheManagerDialog open initialTab="settings" onClose={() => {}} />,
    ),
  );
  await act(async () => Promise.resolve());

  const dialog = document.querySelector('[role="dialog"]')!;
  expect(dialog.textContent).toContain("语音预下载默认范围");
  expect(dialog.textContent).not.toContain("请求经本机地址转发");

  const voiceInput = dialog.querySelector<HTMLInputElement>(
    'input[aria-label="音色 ID"]',
  )!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(
      HTMLInputElement.prototype,
      "value",
    )!.set!.call(voiceInput, "Serena");
    voiceInput.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await act(async () => findButton("保存")!.click());
  await act(async () => Promise.resolve());

  expect(api.saveSpeechConfig).toHaveBeenCalledWith(
    expect.objectContaining({
      provider: "openai",
      baseUrl: "http://127.0.0.1:8000/v1",
      model: "qwen3-tts-0.6b",
      voice: "Serena",
    }),
  );
  expect(dialog.textContent).toContain("朗读设置已保存。");
});

it("marks only active-config ready papers in PaperLibrary and filters with 仅看已预下载", async () => {
  const { PaperLibrary } = await import("../papers/PaperLibrary");
  const { useReaderStore } = await import("../store");
  const { usePaperUI } = await import("../papers/state");
  usePaperUI.setState({
    view: "all",
    query: "",
    selectedId: null,
    picking: false,
    picked: new Set(),
    tagFilter: { match: "all", tags: [] },
  });
  useReaderStore.setState({
    libraryPreferences: {
      papers: { layout: "table" },
    },
  });
  vi.spyOn(api, "journalRankConfig").mockResolvedValue({
    enabled: false,
    hasKey: false,
    selected: [],
    filterMode: "include",
    available: [],
  });
  const docs = [
    {
      id: "doc-stale",
      type: "pdf" as const,
      title: "Ready Paper Title",
      author: "Alice",
      size: 1024,
      createdAt: daysAgo(400),
      lastOpenedAt: daysAgo(400),
      favorite: false,
      percentage: 0.5,
      library: "papers" as const,
      tags: [],
      folders: [],
      metadata: {},
      readingStatus: "reading" as const,
      noteCount: 0,
      highlightCount: 0,
      openQuestionCount: 0,
      attachmentCount: 0,
      related: [],
      category: "article" as const,
      categorySource: "default" as const,
      classificationStatus: "idle" as const,
      classificationError: "",
    },
    {
      id: "doc-unknown-time",
      type: "pdf" as const,
      title: "Unverified Paper Title",
      author: "Bob",
      size: 1024,
      createdAt: daysAgo(10),
      lastOpenedAt: daysAgo(10),
      favorite: false,
      percentage: 0,
      library: "papers" as const,
      tags: [],
      folders: [],
      metadata: {},
      readingStatus: "unread" as const,
      noteCount: 0,
      highlightCount: 0,
      openQuestionCount: 0,
      attachmentCount: 0,
      related: [],
      category: "article" as const,
      categorySource: "default" as const,
      classificationStatus: "idle" as const,
      classificationError: "",
    },
  ];
  await act(async () =>
    root.render(
      <PaperLibrary
        documents={docs}
        trash={[]}
        jobs={new Map()}
        loading={false}
        openDocument={() => {}}
        moveToBooks={() => {}}
      />,
    ),
  );
  await act(async () => Promise.resolve());

  // Only ready papers get the badge (not unverified cache), showing source & voice in tooltip.
  const badges = host.querySelectorAll("[data-speech-ready-badge]");
  expect(badges).toHaveLength(1);
  expect(badges[0].getAttribute("title")).toContain("Vivian");
  expect(badges[0].getAttribute("title")).toContain("OpenAI 兼容");
  expect(host.textContent).toContain("Ready Paper Title");
  expect(host.textContent).toContain("Unverified Paper Title");

  // Toggle "仅看已预下载" -> hides unverified paper.
  const filterBtn = findButton("仅看已预下载")!;
  await act(async () => filterBtn.click());
  expect(host.textContent).toContain("Ready Paper Title");
  expect(host.textContent).not.toContain("Unverified Paper Title");

  // Open audio cache manager directly from library topbar.
  await act(async () => findButton("语音缓存与设置")!.click());
  await act(async () => Promise.resolve());
  expect(document.querySelector('[role="dialog"]')?.textContent).toContain(
    "语音缓存与设置",
  );
});
