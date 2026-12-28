export function hexAtBrightness(hex: number, b: number): string {
  const r = ((hex >> 16) & 0xff) * b;
  const g = ((hex >> 8) & 0xff) * b;
  const bl = (hex & 0xff) * b;
  return `rgb(${r | 0},${g | 0},${bl | 0})`;
}

// drawShape (#3a): fill a 2D primitive at (cx, cy) sized off `r`. The
// caller has already set ctx.fillStyle / ctx.globalAlpha. Each branch
// builds a path and fills it. Stroke-only shapes (chevron, asterisk)
// override fillStyle's effect by stroking with the same colour.
//
// 3D parity is deferred — see lib/encoding.nodeMesh for the existing
// per-type Three.js geometry table; updating it to mirror this 1:1 is
// future work. The 2D mode shipping today gets the legend reading aid;
// the 3D mesh table remains as-is.
export function drawShape(
  ctx: CanvasRenderingContext2D,
  type: string | undefined,
  cx: number, cy: number, r: number,
): void {
  switch (type) {
    case 'Type':
    case 'Struct':
    case 'Interface':
    case 'TypeAlias': {
      // Hexagon — pointy-top variant so it reads distinct from a square.
      ctx.beginPath();
      for (let i = 0; i < 6; i++) {
        const ang = (Math.PI / 3) * i + Math.PI / 6;
        const x = cx + r * Math.cos(ang);
        const y = cy + r * Math.sin(ang);
        if (i === 0) ctx.moveTo(x, y); else ctx.lineTo(x, y);
      }
      ctx.closePath();
      ctx.fill();
      return;
    }
    case 'Package': {
      // Rounded rectangle — the docked-square shape reads as "container".
      const s = r * 1.6;
      const rad = Math.min(2, s / 4);
      const x = cx - s / 2, y = cy - s / 2;
      ctx.beginPath();
      ctx.moveTo(x + rad, y);
      ctx.lineTo(x + s - rad, y);
      ctx.quadraticCurveTo(x + s, y, x + s, y + rad);
      ctx.lineTo(x + s, y + s - rad);
      ctx.quadraticCurveTo(x + s, y + s, x + s - rad, y + s);
      ctx.lineTo(x + rad, y + s);
      ctx.quadraticCurveTo(x, y + s, x, y + s - rad);
      ctx.lineTo(x, y + rad);
      ctx.quadraticCurveTo(x, y, x + rad, y);
      ctx.closePath();
      ctx.fill();
      return;
    }
    case 'Field':
    case 'Variable':
    case 'Constant':
    case 'LocalVariable':
    case 'Parameter': {
      // Small downward-pointing triangle — visually lighter than a circle.
      const tr = r * 0.95;
      ctx.beginPath();
      ctx.moveTo(cx, cy + tr);
      ctx.lineTo(cx - tr, cy - tr * 0.6);
      ctx.lineTo(cx + tr, cy - tr * 0.6);
      ctx.closePath();
      ctx.fill();
      return;
    }
    case 'File': {
      // Diamond / rotated square.
      ctx.beginPath();
      ctx.moveTo(cx, cy - r);
      ctx.lineTo(cx + r, cy);
      ctx.lineTo(cx, cy + r);
      ctx.lineTo(cx - r, cy);
      ctx.closePath();
      ctx.fill();
      return;
    }
    case 'Commit': {
      // 5-point star.
      ctx.beginPath();
      const outer = r * 1.1;
      const inner = r * 0.45;
      for (let i = 0; i < 10; i++) {
        const rad = i % 2 === 0 ? outer : inner;
        const ang = (Math.PI / 5) * i - Math.PI / 2;
        const x = cx + rad * Math.cos(ang);
        const y = cy + rad * Math.sin(ang);
        if (i === 0) ctx.moveTo(x, y); else ctx.lineTo(x, y);
      }
      ctx.closePath();
      ctx.fill();
      return;
    }
    case 'CallSite':
    case 'IfStmt':
    case 'LoopStmt':
    case 'ReturnStmt':
    case 'SwitchStmt':
    case 'Hunk': {
      // Micro dot — 1.5x smaller circle so statement-level + meta-Hunk nodes
      // recede when the type is enabled in NodeTypeFilters.
      ctx.beginPath();
      ctx.arc(cx, cy, r / 1.5, 0, 2 * Math.PI);
      ctx.fill();
      return;
    }
    case 'Goroutine': {
      // Upward-pointing equilateral triangle (concurrency family — pink).
      const tr = r;
      ctx.beginPath();
      ctx.moveTo(cx, cy - tr);
      ctx.lineTo(cx - tr * 0.95, cy + tr * 0.7);
      ctx.lineTo(cx + tr * 0.95, cy + tr * 0.7);
      ctx.closePath();
      ctx.fill();
      return;
    }
    case 'Channel': {
      // Chevron / open arrow — strokes a `>` glyph at radius r.
      ctx.save();
      const stroke = ctx.fillStyle as string | CanvasGradient | CanvasPattern;
      ctx.strokeStyle = typeof stroke === 'string' ? stroke : '#cc66cc';
      ctx.lineWidth = Math.max(1, r / 3);
      ctx.lineCap = 'round';
      ctx.lineJoin = 'round';
      ctx.beginPath();
      ctx.moveTo(cx - r * 0.7, cy - r * 0.7);
      ctx.lineTo(cx + r * 0.4, cy);
      ctx.lineTo(cx - r * 0.7, cy + r * 0.7);
      ctx.stroke();
      ctx.restore();
      return;
    }
    case 'Mutex': {
      // Filled square with a hollow centre — proxies a lock glyph.
      const s = r * 1.5;
      ctx.beginPath();
      ctx.rect(cx - s / 2, cy - s / 2, s, s);
      ctx.fill();
      ctx.save();
      ctx.fillStyle = '#0d0e10';
      const hs = s * 0.4;
      ctx.beginPath();
      ctx.rect(cx - hs / 2, cy - hs / 2, hs, hs);
      ctx.fill();
      ctx.restore();
      return;
    }
    case 'Endpoint': {
      // Asterisk — three lines through (cx, cy).
      ctx.save();
      const stroke = ctx.fillStyle as string | CanvasGradient | CanvasPattern;
      ctx.strokeStyle = typeof stroke === 'string' ? stroke : '#44aaff';
      ctx.lineWidth = Math.max(1, r / 3);
      ctx.lineCap = 'round';
      for (const deg of [0, 60, 120]) {
        const ang = (deg * Math.PI) / 180;
        ctx.beginPath();
        ctx.moveTo(cx - r * Math.cos(ang), cy - r * Math.sin(ang));
        ctx.lineTo(cx + r * Math.cos(ang), cy + r * Math.sin(ang));
        ctx.stroke();
      }
      ctx.restore();
      return;
    }
    default: {
      // Function / Method / unknown → circle (current behaviour).
      ctx.beginPath();
      ctx.arc(cx, cy, r, 0, 2 * Math.PI);
      ctx.fill();
      return;
    }
  }
}
