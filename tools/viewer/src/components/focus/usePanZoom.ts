import { useCallback, useEffect, useRef, useState, type PointerEvent, type RefObject } from 'react';
import type { Transform } from '@/lib/focusLayout';

const MIN_ZOOM = 0.4;
const MAX_ZOOM = 4;
const WHEEL_SPEED = 0.0015;
// A press that moves less than this is a click.
const DRAG_THRESHOLD_PX = 4;

function zoomAt(t: Transform, factor: number, x: number, y: number): Transform {
  const k = Math.min(MAX_ZOOM, Math.max(MIN_ZOOM, t.k * factor));
  return { k, x: x - (x - t.x) * k / t.k, y: y - (y - t.y) * k / t.k };
}

// usePanZoom lets the user drag and zoom the picture. It starts at fit, and
// returns there whenever fitKey changes.
export function usePanZoom(ref: RefObject<SVGSVGElement | null>, fit: Transform, fitKey: string) {
  const [moved, setMoved] = useState<{ key: string; transform: Transform } | null>(null);
  const transform = moved?.key === fitKey ? moved.transform : fit;
  const currentRef = useRef({ transform, fitKey });
  currentRef.current = { transform, fitKey };

  const change = useCallback((next: (t: Transform) => Transform) => {
    const { transform: t, fitKey: key } = currentRef.current;
    setMoved({ key, transform: next(t) });
  }, []);

  const zoomBy = useCallback((factor: number) => {
    const box = ref.current?.getBoundingClientRect();
    if (box) change(t => zoomAt(t, factor, box.width / 2, box.height / 2));
  }, [ref, change]);
  const reset = useCallback(() => setMoved(null), []);

  // React registers wheel listeners as passive, which cannot stop the page
  // from scrolling or zooming.
  useEffect(() => {
    const svg = ref.current;
    if (!svg) return;
    const onWheel = (ev: WheelEvent) => {
      ev.preventDefault();
      const box = svg.getBoundingClientRect();
      const factor = Math.exp(-ev.deltaY * WHEEL_SPEED);
      change(t => zoomAt(t, factor, ev.clientX - box.left, ev.clientY - box.top));
    };
    svg.addEventListener('wheel', onWheel, { passive: false });
    return () => svg.removeEventListener('wheel', onWheel);
  }, [ref, change]);

  const dragRef = useRef<{ x: number; y: number; from: Transform; isDrag: boolean } | null>(null);
  const handlers = {
    onPointerDown: (ev: PointerEvent<SVGSVGElement>) => {
      if (ev.button !== 0) return;
      dragRef.current = { x: ev.clientX, y: ev.clientY, from: transform, isDrag: false };
    },
    onPointerMove: (ev: PointerEvent<SVGSVGElement>) => {
      const drag = dragRef.current;
      if (!drag || ev.buttons === 0) return;
      const dx = ev.clientX - drag.x;
      const dy = ev.clientY - drag.y;
      if (!drag.isDrag && Math.hypot(dx, dy) < DRAG_THRESHOLD_PX) return;
      if (!drag.isDrag) ev.currentTarget.setPointerCapture(ev.pointerId);
      drag.isDrag = true;
      change(() => ({ ...drag.from, x: drag.from.x + dx, y: drag.from.y + dy }));
    },
    // The end of a drag is not a click on the node under the pointer.
    onClickCapture: (ev: { stopPropagation: () => void }) => {
      if (dragRef.current?.isDrag) ev.stopPropagation();
      dragRef.current = null;
    },
  };
  return { transform, zoomBy, reset, handlers };
}
