import { createPortal } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { PDFBlock, ReaderEvents, SpeechAnchor } from "@neoread/core";
import { isSpeechParagraph, ParagraphButton } from "../speech/ParagraphButton";

const speechGutterLeftPx = 28;
const speechMinHeightPx = 22;
const speechVerticalPadPx = 2;

export function hitSpeechParagraph(
  blocks: PDFBlock[],
  px: number,
  py: number,
  width: number,
  height: number,
): PDFBlock | undefined {
  if (width <= 0 || height <= 0 || !blocks.length) return undefined;

  // Priority 1: pointer is directly inside a speakable paragraph's bounds.
  let direct: PDFBlock | undefined;
  let directArea = Infinity;
  for (const block of blocks) {
    const left = block.bounds.x * width;
    const right = (block.bounds.x + block.bounds.width) * width;
    const top = block.bounds.y * height;
    const bottom = (block.bounds.y + block.bounds.height) * height;
    if (px >= left && px <= right && py >= top && py <= bottom) {
      const area = block.bounds.width * block.bounds.height;
      if (area < directArea) {
        direct = block;
        directArea = area;
      }
    }
  }
  if (direct) return direct;

  // Priority 2: pointer is in the left gutter just before a paragraph.
  let best: PDFBlock | undefined;
  let bestExactY = false;
  let bestDx = Infinity;
  let bestDy = Infinity;
  for (const block of blocks) {
    const left = block.bounds.x * width;
    const top = block.bounds.y * height;
    const bottom = (block.bounds.y + block.bounds.height) * height;
    const gutterLeft = Math.max(0, left - speechGutterLeftPx);
    const gutterRight = Math.max(left, 22);
    const gutterTop = top - speechVerticalPadPx;
    const gutterBottom = Math.max(bottom, top + speechMinHeightPx);
    if (
      px < gutterLeft ||
      px > gutterRight ||
      py < gutterTop ||
      py > gutterBottom
    )
      continue;
    const exactY = py >= top && py <= bottom;
    const dx = Math.abs(left - px);
    const dy = exactY ? 0 : Math.min(Math.abs(py - top), Math.abs(py - bottom));
    if (
      !best ||
      (exactY && !bestExactY) ||
      (exactY === bestExactY && (dx < bestDx || (dx === bestDx && dy < bestDy)))
    ) {
      best = block;
      bestExactY = exactY;
      bestDx = dx;
      bestDy = dy;
    }
  }
  return best;
}

export class PDFSpeechButtons {
  private root?: Root;
  private pages = new Map<number, PDFBlock[]>();
  private layers = new Map<number, HTMLElement>();
  private marker = document.createElement("div");
  private current?: PDFBlock;
  private hovered?: { page: number; id: string };
  private hoveredButton?: HTMLElement;
  private listening = false;

  constructor(
    private host: HTMLElement,
    private read: ReaderEvents["readParagraph"],
  ) {
    this.marker.className = "pdf-speech-highlight";
    this.marker.setAttribute("aria-hidden", "true");
  }

  private attach() {
    if (this.listening) return;
    this.listening = true;
    this.host.addEventListener("pointermove", this.handleMove);
    this.host.addEventListener("pointerleave", this.handleLeave);
    this.host.addEventListener("scroll", this.handleLeave, { passive: true });
  }

  private detach() {
    if (!this.listening) return;
    this.listening = false;
    this.host.removeEventListener("pointermove", this.handleMove);
    this.host.removeEventListener("pointerleave", this.handleLeave);
    this.host.removeEventListener("scroll", this.handleLeave);
  }

  private setHovered(next?: { page: number; id: string }, button?: HTMLElement) {
    if (
      this.hovered?.page === next?.page &&
      this.hovered?.id === next?.id &&
      (!next || (this.hoveredButton && this.host.contains(this.hoveredButton)))
    )
      return;
    if (this.hoveredButton) {
      delete this.hoveredButton.dataset.speechVisible;
      this.hoveredButton = undefined;
    }
    this.hovered = next;
    if (!next) return;
    const layer = this.layers.get(next.page);
    const target =
      button ??
      (layer
        ? Array.from(
            layer.querySelectorAll<HTMLElement>(".speech-paragraph"),
          ).find((el) => el.dataset.speechBlock === next.id)
        : undefined);
    if (target) {
      target.dataset.speechVisible = "true";
      this.hoveredButton = target;
    }
  }

  private handleMove = (event: PointerEvent) => {
    const target = event.target as Element | null;
    const directButton = target?.closest<HTMLElement>(
      ".speech-paragraph[data-speech-block]",
    );
    if (directButton && this.host.contains(directButton)) {
      const pageEl = directButton.closest<HTMLElement>(".page");
      const pageNum = Number(pageEl?.dataset.pageNumber);
      const id = directButton.dataset.speechBlock;
      if (id && Number.isFinite(pageNum)) {
        this.setHovered({ page: pageNum, id }, directButton);
        return;
      }
    }
    const pageEl = target?.closest<HTMLElement>(".page");
    if (!pageEl || !this.host.contains(pageEl)) {
      this.setHovered(undefined);
      return;
    }
    const pageNum = Number(pageEl.dataset.pageNumber);
    const blocks = this.pages.get(pageNum);
    if (!blocks?.length) {
      this.setHovered(undefined);
      return;
    }
    const rect = pageEl.getBoundingClientRect();
    const hit = hitSpeechParagraph(
      blocks,
      event.clientX - rect.left,
      event.clientY - rect.top,
      rect.width,
      rect.height,
    );
    this.setHovered(hit ? { page: pageNum, id: hit.id } : undefined);
  };

  private handleLeave = () => {
    this.setHovered(undefined);
  };

  highlight(blocks: PDFBlock[], anchor?: SpeechAnchor) {
    this.current =
      anchor?.side === "source"
        ? blocks.find(
            (block) =>
              block.id === anchor.blockId && block.page === anchor.page,
          )
        : undefined;
    this.marker.remove();
    if (this.current) this.paintHighlight();
  }

  private paintHighlight(rendered?: HTMLElement) {
    if (!this.current) return;
    const { page, bounds } = this.current;
    const node =
      rendered ??
      this.host.querySelector<HTMLElement>(`.page[data-page-number="${page}"]`);
    if (
      !node ||
      Number(node.dataset.pageNumber) !== page ||
      node.contains(this.marker)
    )
      return;
    Object.assign(this.marker.style, {
      left: `${bounds.x * 100}%`,
      top: `${bounds.y * 100}%`,
      width: `${bounds.width * 100}%`,
      height: `${bounds.height * 100}%`,
    });
    node.append(this.marker);
  }

  update(blocks: PDFBlock[], enabled: boolean) {
    if (this.current)
      this.highlight(blocks, {
        side: "source",
        page: this.current.page,
        blockId: this.current.id,
      });
    this.pages.clear();
    if (!enabled || !this.read || !blocks.length) {
      this.clear();
      return;
    }
    for (const block of blocks) {
      if (!isSpeechParagraph(block)) continue;
      const page = this.pages.get(block.page) ?? [];
      page.push(block);
      this.pages.set(block.page, page);
    }
    if (
      this.hovered &&
      !this.pages.get(this.hovered.page)?.some((b) => b.id === this.hovered?.id)
    )
      this.setHovered(undefined);
    this.paint();
  }

  paint(rendered?: HTMLElement) {
    this.paintHighlight(rendered);
    const read = this.read;
    if (!read || !this.pages.size) return this.clear();
    for (const [page, layer] of this.layers) {
      if (!this.pages.has(page) || !this.host.contains(layer)) {
        layer.remove();
        this.layers.delete(page);
      }
    }
    const pages = rendered
      ? [rendered]
      : this.host.querySelectorAll<HTMLElement>(".page[data-painted]");
    for (const page of pages) {
      const number = Number(page.dataset.pageNumber);
      if (!this.pages.has(number) || this.layers.has(number)) continue;
      const layer = document.createElement("div");
      layer.className = "pdf-speech-layer";
      page.append(layer);
      this.layers.set(number, layer);
    }
    if (!this.layers.size) return this.clear();
    this.attach();
    this.root ??= createRoot(document.createElement("div"));
    this.root.render(
      Array.from(this.layers, ([number, layer]) =>
        createPortal(
          this.pages.get(number)!.map(({ id, page, bounds }) => (
            <ParagraphButton
              key={id}
              id={id}
              side="source"
              page={page}
              read={read}
              style={{
                left: `max(0px, calc(${bounds.x * 100}% - 21px))`,
                top: `${bounds.y * 100}%`,
              }}
            />
          )),
          layer,
          String(number),
        ),
      ),
    );
  }

  clear() {
    this.detach();
    this.setHovered(undefined);
    const root = this.root;
    if (root) queueMicrotask(() => root.unmount());
    this.root = undefined;
    for (const layer of this.layers.values()) layer.remove();
    this.layers.clear();
  }
}
