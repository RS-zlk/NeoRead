// @vitest-environment jsdom
import { act } from "react";
import { expect, it, vi } from "vitest";
import { hitSpeechParagraph, PDFSpeechButtons } from "./pdf-speech";

it("attaches headphones only to rendered PDF paragraphs and survives a PDF.js page reset", async () => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  const host = document.createElement("div");
  host.innerHTML =
    '<div class="page" data-page-number="1" data-painted></div><div class="page" data-page-number="2"></div>';
  const page = host.querySelector<HTMLElement>(".page")!;
  const read = vi.fn();
  const buttons = new PDFSpeechButtons(host, read);
  const block = {
    id: "one",
    label: "text",
    page: 1,
    text: "原文。",
    bounds: { x: 0.2, y: 0.1, width: 0.6, height: 0.1 },
  };
  const blocks = [
    block,
    { ...block, id: "head", label: "header" },
    { ...block, id: "two", page: 2 },
  ];
  await act(async () => buttons.update(blocks, true));
  expect(host.querySelectorAll("button")).toHaveLength(1);
  expect(read).not.toHaveBeenCalled();
  const previous = page.querySelector("button")!;
  await act(async () => previous.click());
  const anchor = { page: 1, blockId: "one", side: "source" as const };
  expect(read).toHaveBeenCalledExactlyOnceWith(anchor);
  buttons.highlight(blocks, anchor);
  expect(
    page.querySelector<HTMLElement>(".pdf-speech-highlight")?.style.left,
  ).toBe("20%");
  page.replaceChildren();
  await act(async () => buttons.paint(page));
  expect(page.querySelector("button")).not.toBe(previous);
  expect(page.querySelector("button")?.style.top).toBe("10%");
  expect(page.querySelectorAll(".pdf-speech-highlight")).toHaveLength(1);
  await act(async () => buttons.update(blocks, false));
  expect(host.querySelector(".pdf-speech-layer")).toBeNull();
  expect(page.querySelectorAll(".pdf-speech-highlight")).toHaveLength(1);
  buttons.highlight(blocks);
  expect(page.querySelector(".pdf-speech-highlight")).toBeNull();
  vi.unstubAllGlobals();
});

it("reveals only the hovered PDF paragraph or left-gutter headphone button and respects two-column layouts", async () => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.stubGlobal("PointerEvent", MouseEvent);
  const host = document.createElement("div");
  host.innerHTML = '<div class="page" data-page-number="1" data-painted></div>';
  const page = host.querySelector<HTMLElement>(".page")!;
  page.getBoundingClientRect = () => new DOMRect(100, 50, 1000, 1000);
  const read = vi.fn();
  const buttons = new PDFSpeechButtons(host, read);
  const leftCol = {
    id: "left-1",
    label: "text",
    page: 1,
    text: "Left column paragraph.",
    bounds: { x: 0.08, y: 0.1, width: 0.4, height: 0.12 },
  };
  const rightCol = {
    id: "right-1",
    label: "text",
    page: 1,
    text: "Right column paragraph.",
    bounds: { x: 0.52, y: 0.1, width: 0.4, height: 0.12 },
  };
  await act(async () => buttons.update([leftCol, rightCol], true));

  const leftBtn = page.querySelector<HTMLElement>(
    '.speech-paragraph[data-speech-block="left-1"]',
  )!;
  const rightBtn = page.querySelector<HTMLElement>(
    '.speech-paragraph[data-speech-block="right-1"]',
  )!;
  expect(leftBtn.dataset.speechVisible).toBeUndefined();
  expect(rightBtn.dataset.speechVisible).toBeUndefined();

  // Hovering inside the left column near its right edge (x = 470 on 1000px page)
  // must reveal left-1 and never leak into right-1's left gutter.
  page.dispatchEvent(
    new MouseEvent("pointermove", {
      bubbles: true,
      clientX: 100 + 470,
      clientY: 50 + 150,
    }),
  );
  expect(leftBtn.dataset.speechVisible).toBe("true");
  expect(rightBtn.dataset.speechVisible).toBeUndefined();

  // Hovering in the left gutter just before left-1 (x = 65, 15px left of x=80)
  // keeps left-1 visible.
  page.dispatchEvent(
    new MouseEvent("pointermove", {
      bubbles: true,
      clientX: 100 + 65,
      clientY: 50 + 180,
    }),
  );
  expect(leftBtn.dataset.speechVisible).toBe("true");
  expect(rightBtn.dataset.speechVisible).toBeUndefined();

  // Hovering in the inter-column gutter right before right-1 (x = 505) reveals right-1.
  page.dispatchEvent(
    new MouseEvent("pointermove", {
      bubbles: true,
      clientX: 100 + 505,
      clientY: 50 + 140,
    }),
  );
  expect(leftBtn.dataset.speechVisible).toBeUndefined();
  expect(rightBtn.dataset.speechVisible).toBe("true");

  // Hovering directly over the button keeps it visible.
  rightBtn.dispatchEvent(
    new MouseEvent("pointermove", {
      bubbles: true,
      clientX: 100 + 505,
      clientY: 50 + 105,
    }),
  );
  expect(rightBtn.dataset.speechVisible).toBe("true");

  // Moving to empty whitespace hides all headphone icons.
  page.dispatchEvent(
    new MouseEvent("pointermove", {
      bubbles: true,
      clientX: 100 + 500,
      clientY: 50 + 600,
    }),
  );
  expect(leftBtn.dataset.speechVisible).toBeUndefined();
  expect(rightBtn.dataset.speechVisible).toBeUndefined();

  // Scrolling hides an active hover icon.
  page.dispatchEvent(
    new MouseEvent("pointermove", {
      bubbles: true,
      clientX: 100 + 200,
      clientY: 50 + 140,
    }),
  );
  expect(leftBtn.dataset.speechVisible).toBe("true");
  host.dispatchEvent(new Event("scroll"));
  expect(leftBtn.dataset.speechVisible).toBeUndefined();

  // Direct hitSpeechParagraph check for adjacent short single-line footnotes.
  const foot1 = {
    id: "foot-1",
    label: "text",
    page: 1,
    text: "*Equal contribution.",
    bounds: { x: 0.08, y: 0.85, width: 0.3, height: 0.015 },
  };
  const foot2 = {
    id: "foot-2",
    label: "text",
    page: 1,
    text: "Corresponding author.",
    bounds: { x: 0.08, y: 0.87, width: 0.3, height: 0.015 },
  };
  expect(hitSpeechParagraph([foot1, foot2], 68, 855, 1000, 1000)?.id).toBe(
    "foot-1",
  );
  expect(hitSpeechParagraph([foot1, foot2], 68, 875, 1000, 1000)?.id).toBe(
    "foot-2",
  );

  await act(async () => buttons.update([], false));
  vi.unstubAllGlobals();
});
