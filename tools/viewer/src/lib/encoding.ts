import * as THREE from 'three';
import type { GraphNode, ColorMode } from '@/types';
import { nodeKindSpec, type NodePrimitive } from '@/lib/nodeKinds';
import { clusterColor, languageColor, type ThemedColor } from '@/lib/theme';
import type { CanvasTheme } from '@/lib/useTheme';

export const ALPHA_BY_CONF: Record<string, number> = {
  EXTRACTED: 1.0, INFERRED: 0.7, AMBIGUOUS: 0.4,
};

function nodeColor(node: GraphNode, mode: ColorMode): ThemedColor {
  if (mode === 'community' && node.community_id != null) return clusterColor(node.community_id);
  if (mode === 'type') return nodeKindSpec(node.type).color;
  return languageColor(node.language);
}

// paintedColor is the color a node has on the map. A node that the search box
// finds takes the highlight color, which no color mode uses.
export function paintedColor(
  node: GraphNode, mode: ColorMode, isFound: boolean, theme: CanvasTheme,
): string {
  return isFound ? theme.ui.hl : nodeColor(node, mode)[theme.name];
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
// nodeMaterial(color, opacity).
const MAT = new Map<string, THREE.MeshLambertMaterial>();
function nodeMaterial(color: string, opacity: number): THREE.MeshLambertMaterial {
  // Quantise to 2 decimals so float jitter can't grow the cache.
  const op = Math.round(opacity * 100) / 100;
  const key = `${color}|${op}`;
  let m = MAT.get(key);
  if (!m) {
    m = new THREE.MeshLambertMaterial({
      color,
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

export function paintMesh(mesh: THREE.Mesh, node: GraphNode, color: string): void {
  mesh.material = nodeMaterial(color, ALPHA_BY_CONF[node.confidence ?? ''] ?? 1);
}

export function nodeMesh(n: GraphNode, color: string, crowd: number): THREE.Mesh {
  const mesh = new THREE.Mesh(geometry(nodeKindSpec(n.type).primitive));
  paintMesh(mesh, n, color);
  const scale = 1 + Math.log10(nodeSizeScore(n) + 1) * 0.8;
  mesh.scale.setScalar(Math.min(4, scale) * crowd);
  return mesh;
}
