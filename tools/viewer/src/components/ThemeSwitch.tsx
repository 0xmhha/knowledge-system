'use client';

import type { MouseEvent } from 'react';
import { chooseTheme, useFollowTheme, useThemeChoice, type ThemeChoice } from '@/lib/useTheme';
import styles from './ThemeSwitch.module.css';

const CHOICES: ReadonlyArray<{ id: ThemeChoice; label: string }> = [
  { id: 'system', label: 'System' },
  { id: 'light', label: 'Light' },
  { id: 'dark', label: 'Dark' },
];

// A click with the pointer gives the keyboard back to the page. The arrow keys
// would otherwise change the theme instead of walking through the graph. The
// keyboard also causes clicks, and those have a detail of 0.
const releaseFocus = (ev: MouseEvent<HTMLInputElement>) => {
  if (ev.detail > 0) ev.currentTarget.blur();
};

// ThemeSwitch is the control for the theme. It also keeps the page in step with
// the operating system and the other tabs, so every page needs exactly one.
export default function ThemeSwitch() {
  useFollowTheme();
  const choice = useThemeChoice();
  return (
    <div role="radiogroup" aria-label="Theme" className={styles.group}>
      {CHOICES.map(({ id, label }) => (
        <label key={id} className={styles.option}>
          <input
            type="radio" name="theme" value={id} checked={choice === id}
            onChange={() => chooseTheme(id)} onClick={releaseFocus}
          />
          <span>{label}</span>
        </label>
      ))}
    </div>
  );
}
