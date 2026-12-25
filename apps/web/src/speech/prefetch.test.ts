import { describe, expect, it, vi } from "vitest";
import { api } from "@neoread/api";
import type { PDFBlock, ReaderAdapter, TranslationBlock } from "@neoread/core";
import {
  collectSpeechTextsFromBlocks,
  estimateSpeechPayloadBytes,
  formatSpeechBytes,
  loadDocumentSpeechTexts,
  maxSpeechPrefetchBytes,
  normalizeSpeechPrefetchScope,
  processingPagesTotal,
  resolveDocumentSpeechReflow,
} from "./prefetch";

const block = (
  id: string,
  page: number,
  text: string,
  overrides: Partial<PDFBlock> = {},
): PDFBlock => ({
  id,
  page,
  label: "text",
  text,
  bounds: { x: 0, y: 0, width: 1, height: 0.1 },
  ...overrides,
});

const translated = (
  blockId: string,
  target: string,
  status: TranslationBlock["status"] = "complete",
  source = "Original sentence.",
): TranslationBlock => ({
  blockId,
  sourceHash: `hash-${blockId}`,
  status,
  sentences: [{ source, target }],
});

describe("speech prefetch text extraction", () => {
  it("defaults scope to translation and formats byte sizes cleanly", () => {
    expect(normalizeSpeechPrefetchScope(undefined)).toBe("translation");
    expect(normalizeSpeechPrefetchScope("invalid")).toBe("translation");
    expect(normalizeSpeechPrefetchScope("source")).toBe("source");
    expect(normalizeSpeechPrefetchScope("both")).toBe("both");
    expect(formatSpeechBytes(0)).toBe("0 B");
    expect(formatSpeechBytes(512)).toBe("512 B");
    expect(formatSpeechBytes(2048)).toBe("2.0 KB");
    expect(formatSpeechBytes(2 * 1024 * 1024)).toBe("2.0 MB");
  });

  it("extracts completed translations only, skips formulas/decorations/references, and deduplicates", () => {
    const blocks: PDFBlock[] = [
      block("p2", 2, "Second page English.", {}),
      block("header", 1, "Journal Header", { label: "header" }),
      block("p1", 1, "First page English.", {}),
      block("formula", 1, "E = mc^2", { label: "display_formula" }),
      block("ref", 1, "[1] Vaswani et al.", { label: "reference" }),
      block("p3", 1, "Untranslated paragraph.", {}),
      block("p4", 1, "Duplicate translation source.", {}),
    ];
    const translations: TranslationBlock[] = [
      translated("p1", "第一句。第二句。"),
      translated("p2", "第三句。"),
      translated("p3", "正在翻译中", "pending"),
      translated("p4", "第一句。"),
    ];

    const result = collectSpeechTextsFromBlocks(blocks, translations, {
      scope: "translation",
      skipMath: true,
    });
    expect(result.parsed).toBe(true);
    expect(result.texts).toEqual(["第一句。", "第二句。", "第三句。"]);
    expect(result.translationSentences).toBe(3);
    expect(result.sourceSentences).toBe(0);
    expect(result.totalTranslatableBlocks).toBe(4);
    expect(result.untranslatedBlocks).toBe(1);
    expect(result.totalChars).toBe(12);
  });

  it("supports source and both scopes, putting translation before source in both mode", () => {
    const blocks: PDFBlock[] = [
      block("p1", 1, "Alpha sentence. Formula $x=1$ here."),
      block("f1", 1, "y = ax + b", { label: "display_formula" }),
      block("hdr", 1, "1", { label: "number" }),
    ];
    const translations: TranslationBlock[] = [
      translated("p1", "甲句。"),
    ];

    const sourceSkip = collectSpeechTextsFromBlocks(blocks, translations, {
      scope: "source",
      skipMath: true,
    });
    expect(sourceSkip.texts).toEqual(["Alpha sentence.", "Formula here."]);

    const sourceKeep = collectSpeechTextsFromBlocks(blocks, translations, {
      scope: "source",
      skipMath: false,
    });
    expect(sourceKeep.texts).toEqual([
      "Alpha sentence.",
      "Formula $x=1$ here.",
      "y = ax + b",
    ]);

    const both = collectSpeechTextsFromBlocks(blocks, translations, {
      scope: "both",
      skipMath: true,
    });
    expect(both.texts).toEqual(["甲句。", "Alpha sentence.", "Formula here."]);
    expect(both.translationSentences).toBe(1);
    expect(both.sourceSentences).toBe(2);
  });

  it("matches reflow source rules including bilingual reflow repaired inline math", () => {
    expect(
      resolveDocumentSpeechReflow(
        { documentReadingModes: { d1: "reflow" }, sourceReflow: false },
        "d1",
      ),
    ).toBe(true);
    expect(
      resolveDocumentSpeechReflow(
        { documentReadingModes: { d1: "source" }, sourceReflow: true },
        "d1",
      ),
    ).toBe(true);
    expect(
      resolveDocumentSpeechReflow(
        { documentReadingModes: { d1: "parallel" }, sourceReflow: true },
        "d1",
      ),
    ).toBe(false);

    const blocks: PDFBlock[] = [
      block("img", 1, "caption fallback", { label: "image" }),
      block("p1", 1, "Value x2 holds.", {}),
    ];
    const translations: TranslationBlock[] = [
      {
        blockId: "p1",
        sourceHash: "hash-p1",
        status: "complete",
        sentences: [
          {
            source: "Value $x^2$ holds.",
            anchor: "Value x2 holds.",
            target: "译文。",
          },
        ],
      },
    ];
    const result = collectSpeechTextsFromBlocks(blocks, translations, {
      scope: "source",
      skipMath: true,
      reflow: true,
    });
    expect(result.texts).toEqual(["Value holds."]);
  });

  it("falls back page-by-page for partially parsed PDFs in reader and reports uncovered pages outside reader", async () => {
    const partialBlocks: PDFBlock[] = [
      block("p1", 1, "Parsed page one."),
      block("p3", 3, "Parsed page three."),
    ];
    vi.spyOn(api, "blocks").mockResolvedValue(partialBlocks);
    vi.spyOn(api, "translations").mockResolvedValue([]);
    const reader = {
      getPageCount: () => 3,
      getSpeechPage: vi.fn(async (page: number) => [
        { text: `Fallback page ${page}.` },
      ]),
    } as unknown as ReaderAdapter;

    const inReader = await loadDocumentSpeechTexts(
      "doc-partial",
      { scope: "source", skipMath: true, reflow: false },
      reader,
    );
    expect(inReader.texts).toEqual([
      "Parsed page one.",
      "Fallback page 2.",
      "Parsed page three.",
    ]);
    expect(inReader.uncoveredPages).toBe(0);
    expect(reader.getSpeechPage).toHaveBeenCalledTimes(1);
    expect(reader.getSpeechPage).toHaveBeenCalledWith(2, true, "source");

    const fromLibrary = await loadDocumentSpeechTexts("doc-partial", {
      scope: "source",
      skipMath: true,
      reflow: false,
      pagesTotal: 5,
    });
    expect(fromLibrary.texts).toEqual(["Parsed page one.", "Parsed page three."]);
    expect(fromLibrary.uncoveredPages).toBe(3); // pages 2, 4, 5
    expect(fromLibrary.uncoveredPagesUnknown).toBe(false);

    const fromLibraryUnknownTotal = await loadDocumentSpeechTexts("doc-partial", {
      scope: "source",
      skipMath: true,
      reflow: false,
    });
    expect(fromLibraryUnknownTotal.uncoveredPages).toBe(1); // page 2
    expect(fromLibraryUnknownTotal.uncoveredPagesUnknown).toBe(true);

    // Reflow mode also reports uncovered pages when the document is only partially parsed.
    const reflowPartial = await loadDocumentSpeechTexts("doc-partial", {
      scope: "source",
      skipMath: true,
      reflow: true,
      pagesTotal: 10,
    });
    expect(reflowPartial.uncoveredPages).toBe(8); // page 2 + pages 4..10
    expect(reflowPartial.uncoveredPagesUnknown).toBe(false);
    vi.restoreAllMocks();
  });

  it("extracts total pages from processing jobs and matches the 4 MiB server body limit", () => {
    expect(processingPagesTotal(undefined)).toBeUndefined();
    expect(processingPagesTotal({ pagesTotal: 0 })).toBeUndefined();
    expect(processingPagesTotal({ pagesTotal: 10 })).toBe(10);
    expect(
      processingPagesTotal({
        pagesTotal: 0,
        bookLayout: { status: "running", pagesDone: 2, pagesTotal: 12 },
      }),
    ).toBe(12);

    // 5000 sentences (~4.10 MB JSON) fits under the server's exact 4 MiB limit.
    const sentences = Array.from(
      { length: 5000 },
      (_, i) => `${String(i).padStart(4, "0")}${"测".repeat(270)}。`,
    );
    const bytes = estimateSpeechPayloadBytes("v1", sentences, "source");
    expect(bytes).toBeGreaterThan(3.8 * 1024 * 1024);
    expect(bytes).toBeLessThanOrEqual(maxSpeechPrefetchBytes);
  });

  it("falls back to reader.getSpeechPage for unparsed PDFs in source mode", async () => {
    vi.spyOn(api, "blocks").mockResolvedValue([]);
    vi.spyOn(api, "translations").mockResolvedValue([]);
    const reader = {
      getPageCount: () => 2,
      getSpeechPage: vi.fn(async (page: number) => [
        { text: `Page ${page} line.` },
      ]),
    } as unknown as ReaderAdapter;

    const source = await loadDocumentSpeechTexts(
      "doc-1",
      { scope: "source", skipMath: true },
      reader,
    );
    expect(source.parsed).toBe(false);
    expect(source.texts).toEqual(["Page 1 line.", "Page 2 line."]);

    const translationOnly = await loadDocumentSpeechTexts(
      "doc-1",
      { scope: "translation", skipMath: true },
      reader,
    );
    expect(translationOnly.texts).toEqual([]);
    vi.restoreAllMocks();
  });
});
