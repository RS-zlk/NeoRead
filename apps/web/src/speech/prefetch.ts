import { api, type SpeechPrefetchScope } from "@neoread/api";
import {
  isPDFPageDecoration,
  type PDFBlock,
  type Processing,
  type ReaderAdapter,
  type ReaderTheme,
  type TranslationBlock,
} from "@neoread/core";
import { restoredSource, translatedText } from "../translation/reflow";
import { showsOriginal } from "../translation/TranslationText";
import { isSpeechParagraph } from "./ParagraphButton";
import { isSpeechFormula, speechParts } from "./text";

export const defaultSpeechPrefetchScope: SpeechPrefetchScope = "translation";
export const maxSpeechPrefetchTexts = 10000;
export const maxSpeechPrefetchBytes = 4 * 1024 * 1024;

export function processingPagesTotal(
  job?: Pick<Processing, "pagesTotal" | "bookLayout">,
): number | undefined {
  const total = Math.max(
    job?.pagesTotal ?? 0,
    job?.bookLayout?.pagesTotal ?? 0,
  );
  return total > 0 ? total : undefined;
}

export function normalizeSpeechPrefetchScope(
  value: unknown,
): SpeechPrefetchScope {
  return value === "translation" || value === "source" || value === "both"
    ? value
    : defaultSpeechPrefetchScope;
}

export function resolveDocumentSpeechReflow(
  theme: Pick<ReaderTheme, "documentReadingModes" | "sourceReflow">,
  documentId: string,
) {
  const mode = theme.documentReadingModes?.[documentId] ?? "source";
  return (
    mode === "reflow" || (mode === "source" && theme.sourceReflow === true)
  );
}

export function estimateSpeechPayloadBytes(
  revision: string,
  texts: string[],
  scope?: SpeechPrefetchScope,
  provider?: string,
) {
  const body: Record<string, unknown> = { revision, texts };
  if (scope) body.scope = scope;
  if (provider) body.provider = provider;
  return new TextEncoder().encode(JSON.stringify(body)).byteLength;
}

export function formatSpeechBytes(bytes: number) {
  if (!Number.isFinite(bytes) || bytes <= 0) return "0 B";
  if (bytes < 1024) return `${Math.round(bytes)} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

export interface CollectedSpeechTexts {
  texts: string[];
  totalChars: number;
  translationSentences: number;
  sourceSentences: number;
  untranslatedBlocks: number;
  totalTranslatableBlocks: number;
  uncoveredPages: number;
  uncoveredPagesUnknown: boolean;
  parsed: boolean;
}

function appendParts(
  raw: string,
  page: number | undefined,
  blockId: string | undefined,
  skipMath: boolean,
  seen: Set<string>,
  texts: string[],
) {
  let added = 0;
  for (const part of speechParts(raw, page, blockId, skipMath)) {
    if (seen.has(part.text)) continue;
    seen.add(part.text);
    texts.push(part.text);
    added++;
  }
  return added;
}

function appendSourceBlock(
  block: PDFBlock,
  byId: Map<string, TranslationBlock>,
  skipMath: boolean,
  reflow: boolean,
  seen: Set<string>,
  texts: string[],
) {
  if (reflow) {
    if (isSpeechFormula(block)) {
      if (!skipMath && block.text.trim()) {
        return appendParts(block.text, block.page, block.id, skipMath, seen, texts);
      }
      return 0;
    }
    if (!isSpeechParagraph(block)) return 0;
    const translation = byId.get(block.id);
    const text = showsOriginal(block)
      ? block.text.trim()
      : restoredSource(block.text, translation);
    return text ? appendParts(text, block.page, block.id, skipMath, seen, texts) : 0;
  }
  if (!block.text.trim() || isPDFPageDecoration(block)) return 0;
  if (skipMath && isSpeechFormula(block)) return 0;
  return appendParts(block.text, block.page, block.id, skipMath, seen, texts);
}

/**
 * Extracts the exact deduplicated sentence texts that read-aloud playback will
 * request for a parsed PDF, matching PDFReadingView (translation & reflow)
 * and PDFReader (standard source) so pre-downloaded cache keys align 1:1.
 */
export function collectSpeechTextsFromBlocks(
  blocks: PDFBlock[],
  translations: TranslationBlock[],
  options: {
    scope: SpeechPrefetchScope;
    skipMath: boolean;
    reflow?: boolean;
    pagesTotal?: number;
  },
): CollectedSpeechTexts {
  const { scope, skipMath, reflow = false, pagesTotal } = options;
  const ordered = [...blocks].sort((a, b) => a.page - b.page);
  const byId = new Map(translations.map((item) => [item.blockId, item]));
  const seen = new Set<string>();
  const texts: string[] = [];
  let translationSentences = 0;
  let sourceSentences = 0;
  let untranslatedBlocks = 0;
  let totalTranslatableBlocks = 0;

  // Prefer translation first when downloading both, so an early cancel still
  // leaves the default Chinese translation cached.
  if (scope === "translation" || scope === "both") {
    for (const block of ordered) {
      if (isSpeechFormula(block) || !isSpeechParagraph(block)) continue;
      if (showsOriginal(block)) continue;
      totalTranslatableBlocks++;
      const text = translatedText(byId.get(block.id));
      if (!text) {
        untranslatedBlocks++;
        continue;
      }
      translationSentences += appendParts(
        text,
        block.page,
        block.id,
        skipMath,
        seen,
        texts,
      );
    }
  }

  let uncoveredPages = 0;
  let uncoveredPagesUnknown = false;
  if (scope === "source" || scope === "both") {
    const pagesWithBlocks = new Set<number>();
    let maxPage = 0;
    for (const block of ordered) {
      if (block.page > maxPage) maxPage = block.page;
      if (block.text.trim()) pagesWithBlocks.add(block.page);
      sourceSentences += appendSourceBlock(
        block,
        byId,
        skipMath,
        reflow,
        seen,
        texts,
      );
    }
    const knownTotalPages =
      typeof pagesTotal === "number" &&
      Number.isInteger(pagesTotal) &&
      pagesTotal > 0
        ? pagesTotal
        : undefined;
    const totalPages = Math.max(maxPage, knownTotalPages ?? 0);
    if (totalPages > 0) {
      for (let p = 1; p <= totalPages; p++) {
        if (!pagesWithBlocks.has(p)) uncoveredPages++;
      }
    }
    if (knownTotalPages === undefined && maxPage > 0) {
      uncoveredPagesUnknown = true;
    }
  }

  let totalChars = 0;
  for (const text of texts) totalChars += Array.from(text).length;

  return {
    texts,
    totalChars,
    translationSentences,
    sourceSentences,
    untranslatedBlocks,
    totalTranslatableBlocks,
    uncoveredPages,
    uncoveredPagesUnknown,
    parsed: blocks.length > 0,
  };
}

export async function loadDocumentSpeechTexts(
  documentId: string,
  options: {
    scope: SpeechPrefetchScope;
    skipMath: boolean;
    reflow?: boolean;
    pagesTotal?: number;
  },
  reader?: ReaderAdapter,
  signal?: AbortSignal,
): Promise<CollectedSpeechTexts> {
  const reflow = options.reflow === true;
  const needsTranslations = options.scope !== "source" || reflow;
  const [blocks, translations] = await Promise.all([
    api.blocks(documentId, signal),
    needsTranslations
      ? api.translations(documentId, signal)
      : Promise.resolve<TranslationBlock[]>([]),
  ]);
  signal?.throwIfAborted();

  // When inside an active PDF reader in non-reflow mode, mirror PDFReader's
  // per-page fallback (parsed blocks where present, PDF.js text layer on pages
  // without blocks) so partially parsed and unparsed PDFs match playback 1:1.
  if (
    options.scope !== "translation" &&
    !reflow &&
    reader?.getSpeechPage &&
    reader.getPageCount
  ) {
    const pageCount = reader.getPageCount();
    const ordered = [...blocks].sort((a, b) => a.page - b.page);
    const byId = new Map(translations.map((item) => [item.blockId, item]));
    const blocksByPage = new Map<number, PDFBlock[]>();
    for (const block of ordered) {
      const list = blocksByPage.get(block.page) ?? [];
      list.push(block);
      blocksByPage.set(block.page, list);
    }

    const seen = new Set<string>();
    const texts: string[] = [];
    let translationSentences = 0;
    let sourceSentences = 0;
    let untranslatedBlocks = 0;
    let totalTranslatableBlocks = 0;

    if (options.scope === "both") {
      for (const block of ordered) {
        if (isSpeechFormula(block) || !isSpeechParagraph(block)) continue;
        if (showsOriginal(block)) continue;
        totalTranslatableBlocks++;
        const text = translatedText(byId.get(block.id));
        if (!text) {
          untranslatedBlocks++;
          continue;
        }
        translationSentences += appendParts(
          text,
          block.page,
          block.id,
          options.skipMath,
          seen,
          texts,
        );
      }
    }

    for (let page = 1; page <= pageCount; page++) {
      signal?.throwIfAborted();
      const pageBlocks = blocksByPage.get(page);
      const hasNonEmptyBlocks = !!pageBlocks?.some((b) => b.text.trim());
      if (hasNonEmptyBlocks) {
        for (const block of pageBlocks!) {
          sourceSentences += appendSourceBlock(
            block,
            byId,
            options.skipMath,
            false,
            seen,
            texts,
          );
        }
      } else {
        const fallbackBlocks = await reader.getSpeechPage(
          page,
          options.skipMath,
          "source",
        );
        signal?.throwIfAborted();
        for (const block of fallbackBlocks) {
          sourceSentences += appendParts(
            block.text,
            page,
            block.blockId,
            options.skipMath,
            seen,
            texts,
          );
        }
      }
    }

    let totalChars = 0;
    for (const text of texts) totalChars += Array.from(text).length;
    return {
      texts,
      totalChars,
      translationSentences,
      sourceSentences,
      untranslatedBlocks,
      totalTranslatableBlocks,
      uncoveredPages: 0,
      uncoveredPagesUnknown: false,
      parsed: blocks.length > 0,
    };
  }

  return collectSpeechTextsFromBlocks(blocks, translations, {
    scope: options.scope,
    skipMath: options.skipMath,
    reflow,
    pagesTotal: options.pagesTotal,
  });
}
