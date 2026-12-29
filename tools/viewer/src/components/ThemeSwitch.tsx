'use client';

import { chooseTheme, useFollowTheme, useThemeChoice, type ThemeChoice } from '@/lib/useTheme';
import ChoiceGroup from './ChoiceGroup';

const CHOICES: ReadonlyArray<{ id: ThemeChoice; label: string }> = [
  { id: 'system', label: 'System' },
  { id: 'light', label: 'Light' },
  { id: 'dark', label: 'Dark' },
];

// ThemeSwitch is the control for the theme. It also keeps the page in step with
// the operating system and the other tabs, so every page needs exactly one.
export default function ThemeSwitch() {
  useFollowTheme();
  return <ChoiceGroup name="Theme" choices={CHOICES} chosen={useThemeChoice()} onChoose={chooseTheme} />;
}
