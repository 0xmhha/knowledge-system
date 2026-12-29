'use client';

import { useEffect } from 'react';
import { create } from 'zustand';
import { onSettingFromOtherTab, readSetting, saveSetting } from './savedSetting';
import { THEME_KEY, type Theme } from './theme';

export type ThemeChoice = 'system' | Theme;

// The interface colors that canvases use. CSS variables do not work there.
const UI_COLORS = [
  'bg', 'panel', 'raised', 'text', 'sub', 'border', 'accent', 'on-accent',
  'danger', 'danger-bg', 'ok', 'hl', 'ring',
] as const;

export interface CanvasTheme {
  name: Theme;
  ui: Readonly<Record<(typeof UI_COLORS)[number], string>>;
}

// The build shortens #ffffff to #fff.
function fullHex(color: string): string {
  return color.length === 4 ? color.replace(/[^#]/g, '$&$&') : color;
}

function canvasTheme(name: Theme, read: (variable: string) => string): CanvasTheme {
  const ui = Object.fromEntries(UI_COLORS.map(color => [color, fullHex(read(`--${color}`))]));
  return { name, ui: ui as CanvasTheme['ui'] };
}

interface ThemeState {
  choice: ThemeChoice;
  theme: CanvasTheme;
}

// The exported pages and the first render in the browser have to agree, so both
// start with this. useFollowTheme then puts in what the user chose.
const useThemeStore = create<ThemeState>(() => ({
  choice: 'system', theme: canvasTheme('dark', () => ''),
}));

// useTheme is for what is drawn on a canvas. Everything else gets its colors
// from CSS and needs no new render when the theme changes.
export const useTheme = (): CanvasTheme => useThemeStore(s => s.theme);

export const useThemeChoice = (): ThemeChoice => useThemeStore(s => s.choice);

const lightSystem = (): MediaQueryList => window.matchMedia('(prefers-color-scheme: light)');

function show(choice: ThemeChoice): void {
  const name = choice === 'system' ? (lightSystem().matches ? 'light' : 'dark') : choice;
  const page = document.documentElement;
  page.dataset.theme = name;
  const style = getComputedStyle(page);
  useThemeStore.setState({
    choice, theme: canvasTheme(name, variable => style.getPropertyValue(variable).trim()),
  });
}

function savedChoice(): ThemeChoice {
  const saved = readSetting(THEME_KEY);
  return saved === 'light' || saved === 'dark' ? saved : 'system';
}

export function chooseTheme(choice: ThemeChoice): void {
  saveSetting(THEME_KEY, choice);
  show(choice);
}

// useFollowTheme keeps the page in the theme of the user: the saved one, one
// chosen in another tab, or the one of the operating system.
export function useFollowTheme(): void {
  useEffect(() => {
    const system = lightSystem();
    const onSystem = () => show(useThemeStore.getState().choice);
    const showSaved = () => show(savedChoice());
    showSaved();
    system.addEventListener('change', onSystem);
    const stopFollowing = onSettingFromOtherTab(THEME_KEY, showSaved);
    return () => {
      system.removeEventListener('change', onSystem);
      stopFollowing();
    };
  }, []);
}
