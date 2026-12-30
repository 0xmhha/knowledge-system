'use client';

import { TEXT_SIZES } from '@/lib/textSize';
import { chooseTextSize, useFollowTextSize, useTextSizeChoice } from '@/lib/useTextSize';
import ChoiceGroup from './ChoiceGroup';

const CHOICES = TEXT_SIZES.map(size => ({ id: size, label: size }));

// TextSizeSwitch is the control for the text size. It also keeps the page in step
// with the other tabs, so every page needs exactly one.
export default function TextSizeSwitch() {
  useFollowTextSize();
  return (
    <ChoiceGroup name="Text size" choices={CHOICES} chosen={useTextSizeChoice()} onChoose={chooseTextSize} />
  );
}
