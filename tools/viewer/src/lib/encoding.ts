import * as THREE from 'three';
import type { GraphNode, ColorMode } from '@/types';
import { FALLBACK_KIND, nodeKindSpec, type NodePrimitive } from '@/lib/nodeKinds';

// Language palette. Brightened for the dark canvas — the previous
// values were brand colours picked for light backgrounds: Solidity's
// 0x3c3c3d (near-black) was invisible and the 0x888888 fallback read
// as "disabled". Hues kept recognisable (Go cyan, TS blue, Sol amber).
const LANG_COLOR_HEX: Record<string, number> = { go: 0x29c7e8, ts: 0x5c9eff, sol: 0xffc46b };
const FALLBACK_HEX = FALLBACK_KIND.color;

// As-you-type search highlight (projector-style): matched nodes tint
// warm red while the query is non-empty, restoring their palette colour
// the moment the query clears. Deliberately outside every palette above
// so a highlighted node is unambiguous in any color mode.
export const SEARCH_HIGHLIGHT_HEX = 0xff5a4f;
export const SEARCH_HIGHLIGHT_CSS = '#ff5a4f';

// hexCss: single source of truth between the 3D (hex number) and 2D
// (CSS string) colour paths — the old duplicated tables drifted.
export function hexCss(hex: number): string {
  return `#${hex.toString(16).padStart(6, '0')}`;
}

export const ALPHA_BY_CONF: Record<string, number> = {
  EXTRACTED: 1.0, INFERRED: 0.7, AMBIGUOUS: 0.4,
};

// Decision #1 (recommended): hash-based deterministic HSL.
// - Same community always yields the same hue across sessions.
// - Hue spread uses the 137.5° golden angle so adjacent IDs land on
//   visually distinct hues (the same trick used by D3's interpolateRainbow
//   variants).
// - S/L: 55%/55% 는 2D 캔버스에선 읽혔지만 3D 에서 어두웠다 — Lambert
//   재질은 조명 각도에 따라 원색보다 어둡게 렌더되므로, 다크 배경에서
//   커뮤니티 색이 배경에 묻혔다(user feedback). 72%/66% 로 상향해 조명
//   감쇠 후에도 밝은 색으로 남게 한다. null 폴백도 0x888888 → 밝은 회색.
export function communityColorHex(communityId: number | undefined | null): number {
  if (communityId == null) return 0xb0b3c6;
  const hue = (communityId * 137.508) % 360;
  return hslToRgbHex(hue / 360, 0.72, 0.66);
}

export function communityColorCss(communityId: number | undefined | null): string {
  if (communityId == null) return '#b0b3c6';
  const hue = ((communityId * 137.508) % 360 + 360) % 360;
  return `hsl(${hue.toFixed(0)} 72% 66%)`;
}

export function nodeColorHex(node: GraphNode, mode: ColorMode): number {
  if (mode === 'community' && node.community_id != null) return communityColorHex(node.community_id);
  if (mode === 'type') return nodeKindSpec(node.type).color;
  return LANG_COLOR_HEX[node.language ?? ''] ?? FALLBACK_HEX;
}

export function nodeColorCss(node: GraphNode, mode: ColorMode): string {
  if (mode === 'community' && node.community_id != null) return communityColorCss(node.community_id);
  return hexCss(nodeColorHex(node, mode));
}

// nodeSizeScore: the value that drives node prominence (3D mesh scale,
// 2D radius). It is the graph degree, so hubs stand out. usage_score is not
// comparable between nodes: the API sends a hub weight far below 1 for some
// and a raw degree for the others, which drew the real hubs smallest.
export function nodeSizeScore(n: GraphNode): number {
  return ((n.in_degree ?? 0) + (n.out_degree ?? 0)) / 8;
}

// Low segment counts on purpose: with thousands of meshes the vertex count
// is a real cost, and the difference is invisible at typical distance.
const GEOMETRY: Record<NodePrimitive, () => THREE.BufferGeometry> = {
  'sphere':      () => new THREE.SphereGeometry(3.6, 12, 8),
  'box':         () => new THREE.BoxGeometry(5.6, 5.6, 5.6),
  'torus':       () => new THREE.TorusGeometry(3.6, 1.4, 6, 14),
  'hex-prism':   () => new THREE.CylinderGeometry(5, 5, 5, 6),
  'cone':        () => new THREE.ConeGeometry(4, 8, 12),
  'slab':        () => new THREE.BoxGeometry(7, 2, 3.5),
  'octahedron':  () => new THREE.OctahedronGeometry(4.4),
  'tetrahedron': () => new THREE.TetrahedronGeometry(4.8),
  'icosahedron': () => new THREE.IcosahedronGeometry(3.8),
};

const geometryCache = new Map<NodePrimitive, THREE.BufferGeometry>();
function geometry(primitive: NodePrimitive): THREE.BufferGeometry {
  let g = geometryCache.get(primitive);
  if (!g) {
    g = GEOMETRY[primitive]();
    geometryCache.set(primitive, g);
  }
  return g;
}

// P1: shared-material cache. The previous implementation allocated a
// fresh MeshStandardMaterial (PBR — the most expensive stock material)
// per node, which meant N materials + N uniform uploads + zero batching
// at 5K+ nodes. Raw 3d-force-graph's default is a *cached* Lambert
// material keyed by color/opacity — we mirror that exactly. Opacity
// values come from small discrete sets (ALPHA_BY_CONF × FOCUS_OPACITY ×
// dim 0.2), so the cache stays bounded (~palette × ~8 opacity tiers)
// regardless of node count.
//
// IMPORTANT: because materials are shared, callers must never mutate a
// mesh's material in place (opacity/color). To change appearance, swap
// the mesh's material reference for another cache entry via
// nodeMaterial(colorHex, opacity) — see GraphCanvas's focus-halo effect.
const MAT = new Map<string, THREE.MeshLambertMaterial>();
export function nodeMaterial(colorHex: number, opacity: number): THREE.MeshLambertMaterial {
  // Quantise to 2 decimals so float jitter can't grow the cache.
  const op = Math.round(opacity * 100) / 100;
  const key = `${colorHex}|${op}`;
  let m = MAT.get(key);
  if (!m) {
    m = new THREE.MeshLambertMaterial({
      color: colorHex,
      transparent: op < 1,
      opacity: op,
    });
    MAT.set(key, m);
  }
  return m;
}

// crowdScale enlarges the 3D meshes of a large graph. Its layout fills more
// space, so the camera stands further away and unscaled nodes shrink to a pixel
// or two. The half steps keep the value, and with it every mesh, unchanged when
// only a few nodes are added.
const CROWD_BASE_NODES = 100;
export function crowdScale(nodeCount: number): number {
  return Math.max(1, Math.round(Math.cbrt(nodeCount / CROWD_BASE_NODES) * 2) / 2);
}

export function nodeMesh(n: GraphNode, mode: ColorMode, crowd: number): THREE.Mesh {
  const g = geometry(nodeKindSpec(n.type).primitive);
  const mat = nodeMaterial(nodeColorHex(n, mode), ALPHA_BY_CONF[n.confidence ?? ''] ?? 1.0);
  const mesh = new THREE.Mesh(g, mat);
  const scale = 1 + Math.log10(nodeSizeScore(n) + 1) * 0.8;
  const clamped = Math.min(4, scale) * crowd;
  mesh.scale.setScalar(clamped);
  // baseScale lets animation code (BFS ripple) multiply and then restore
  // the usage-derived size. The previous ripple reset to setScalar(1),
  // silently flattening every node to uniform size after the first pulse.
  mesh.userData.baseScale = clamped;
  return mesh;
}

function hslToRgbHex(h: number, s: number, l: number): number {
  const f = (n: number) => {
    const k = (n + h * 12) % 12;
    const a = s * Math.min(l, 1 - l);
    const c = l - a * Math.max(-1, Math.min(k - 3, 9 - k, 1));
    return Math.round(c * 255);
  };
  return (f(0) << 16) | (f(8) << 8) | f(4);
}
