import { useCallback, useEffect, useRef, type MutableRefObject } from 'react';

type Animated = { pauseAnimation?: () => void; resumeAnimation?: () => void };

// useIdleWhenCovered stops the map from drawing while the focus view covers it.
// A layout advances only while the map draws, so a running one finishes first.
// layoutInputs are the values that restart the layout. The returned function
// reports that the layout has settled.
export function useIdleWhenCovered(
  fgRef: MutableRefObject<unknown>, covered: boolean, layoutInputs: ReadonlyArray<unknown>,
): () => void {
  const settledRef = useRef(false);
  const coveredRef = useRef(covered);
  coveredRef.current = covered;

  const update = useCallback(() => {
    const fg = fgRef.current as Animated | null;
    if (coveredRef.current && settledRef.current) fg?.pauseAnimation?.();
    else fg?.resumeAnimation?.();
  }, [fgRef]);

  useEffect(() => {
    settledRef.current = false;
    update();
    // eslint-disable-next-line react-hooks/exhaustive-deps -- the inputs are the trigger
  }, layoutInputs);
  useEffect(update, [covered, update]);

  const timerRef = useRef<ReturnType<typeof setTimeout>>();
  useEffect(() => () => clearTimeout(timerRef.current), []);

  return useCallback(() => {
    settledRef.current = true;
    // This runs inside a frame, which asks for the next one when it ends.
    clearTimeout(timerRef.current);
    timerRef.current = setTimeout(update, 0);
  }, [update]);
}
