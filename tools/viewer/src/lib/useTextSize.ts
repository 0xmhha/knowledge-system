'use client';

import { useEffect } from 'react';
import { create } from 'zustand';
import { onSettingFromOtherTab, readSetting, saveSetting } from './savedSetting';
import { DEFAULT_TEXT_SIZE, TEXT_SIZE_KEY, TEXT_SIZES, type TextSize } from './textSize';

// CanvasText holds the text sizes in pixels and the fonts, for what is drawn or
// measured on a canvas. CSS variables do not work there.
export interface CanvasText {
  title: number;
  name: number;
  body: number;
  small: number;
  min: number;
  ui: string;
  code: string;
}

function canvasText(read: (variable: string) => string): CanvasText {
  const size = (name: string) => parseFloat(read(`--fs-${name}`)) || 0;
  return {
    title: size('title'), name: size('name'), body: size('body'), small: size('small'), min: size('min'),
    ui: read('--font-ui'), code: read('--font-code'),
  };
}

interface TextSizeState {
  choice: TextSize;
  text: CanvasText;
}

// The exported pages and the first render in the browser have to agree, so both
// start with this. useFollowTextSize then puts in what the user chose.
const useTextSizeStore = create<TextSizeState>(() => ({
  choice: DEFAULT_TEXT_SIZE, text: canvasText(() => ''),
}));

// useCanvasText is for what is drawn on a canvas. Everything else gets its size
// from CSS and needs no new render when the user changes it.
export const useCanvasText = (): CanvasText => useTextSizeStore(s => s.text);

export const useTextSizeChoice = (): TextSize => useTextSizeStore(s => s.choice);

function show(choice: TextSize): void {
  const page = document.documentElement;
  page.dataset.textSize = choice;
  const style = getComputedStyle(page);
  useTextSizeStore.setState({
    choice, text: canvasText(variable => style.getPropertyValue(variable).trim()),
  });
}

function savedChoice(): TextSize {
  const saved = readSetting(TEXT_SIZE_KEY);
  return TEXT_SIZES.find(size => size === saved) ?? DEFAULT_TEXT_SIZE;
}

export function chooseTextSize(choice: TextSize): void {
  saveSetting(TEXT_SIZE_KEY, choice);
  show(choice);
}

// useFollowTextSize keeps the page in the text size of the user: the saved one,
// or one chosen in another tab.
export function useFollowTextSize(): void {
  useEffect(() => {
    const showSaved = () => show(savedChoice());
    showSaved();
    return onSettingFromOtherTab(TEXT_SIZE_KEY, showSaved);
  }, []);
}
