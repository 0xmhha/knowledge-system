import type { MouseEvent } from 'react';
import styles from './ChoiceGroup.module.css';

interface Props<T extends string> {
  // name is the accessible name of the group.
  name: string;
  choices: ReadonlyArray<{ id: T; label: string }>;
  chosen: T;
  onChoose: (id: T) => void;
}

// A click with the pointer gives the keyboard back to the page. The arrow keys
// would otherwise change the choice instead of walking through the graph. The
// keyboard also causes clicks, and those have a detail of 0.
const releaseFocus = (ev: MouseEvent<HTMLInputElement>) => {
  if (ev.detail > 0) ev.currentTarget.blur();
};

// ChoiceGroup is a row of buttons of which one is always on.
export default function ChoiceGroup<T extends string>({ name, choices, chosen, onChoose }: Props<T>) {
  return (
    <div role="radiogroup" aria-label={name} title={name} className={styles.group}>
      {choices.map(({ id, label }) => (
        <label key={id} className={styles.option}>
          <input
            type="radio" name={name} value={id} checked={chosen === id}
            onChange={() => onChoose(id)} onClick={releaseFocus}
          />
          <span>{label}</span>
        </label>
      ))}
    </div>
  );
}
