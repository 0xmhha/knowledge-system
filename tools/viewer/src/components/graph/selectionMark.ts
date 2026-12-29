import * as THREE from 'three';
import type { GraphNode } from '@/types';

// The ring that shows on the map which node was selected last.
const RING_COLOR = '#00ddff';
const RING_INNER_COLOR = '#ffffff';
const RING_GAP_PX = 4;
const RING_WIDTH_PX = 3;
// The smallest ring radius on screen in 3D, so that it stays visible from afar.
const MIN_RADIUS_PX = 16;
const RADIUS_FACTOR = 1.6;
const TEXTURE_SIZE = 128;

function strokeRing(ctx: CanvasRenderingContext2D, x: number, y: number, r: number, width: number) {
  const circle = (color: string, radius: number, lineWidth: number) => {
    ctx.strokeStyle = color;
    ctx.lineWidth = lineWidth;
    ctx.beginPath();
    ctx.arc(x, y, radius, 0, 2 * Math.PI);
    ctx.stroke();
  };
  circle(RING_COLOR, r, width);
  circle(RING_INNER_COLOR, r - width * 2 / 3, width / 3);
}

// drawMark draws the ring on the 2D map, around a node of the given radius.
export function drawMark(
  ctx: CanvasRenderingContext2D, node: GraphNode, radius: number, globalScale: number,
): void {
  if (node.x == null || node.y == null) return;
  strokeRing(ctx, node.x, node.y, radius + RING_GAP_PX / globalScale, RING_WIDTH_PX / globalScale);
}

// createMark returns the ring for the 3D map, to be added to a node's mesh. It
// faces the camera and shows through the nodes in front of it.
export function createMark(): THREE.Sprite {
  const canvas = document.createElement('canvas');
  canvas.width = canvas.height = TEXTURE_SIZE;
  const ctx = canvas.getContext('2d');
  const width = TEXTURE_SIZE / 14;
  if (ctx) strokeRing(ctx, TEXTURE_SIZE / 2, TEXTURE_SIZE / 2, (TEXTURE_SIZE - width) / 2, width);
  const mark = new THREE.Sprite(new THREE.SpriteMaterial({
    map: new THREE.CanvasTexture(canvas), depthTest: false, transparent: true,
  }));
  mark.renderOrder = 1;
  mark.frustumCulled = false;
  // Clicks go to the node.
  mark.raycast = () => {};
  // Filled anew in every frame.
  const position = new THREE.Vector3();
  const viewSize = new THREE.Vector2();
  mark.onBeforeRender = (renderer, _scene, camera) => {
    const mesh = mark.parent as THREE.Mesh | null;
    if (!mesh || !(camera instanceof THREE.PerspectiveCamera)) return;
    if (!mesh.geometry.boundingSphere) mesh.geometry.computeBoundingSphere();
    const nodeRadius = (mesh.geometry.boundingSphere?.radius ?? 1) * mesh.scale.x;
    const distance = camera.position.distanceTo(mesh.getWorldPosition(position));
    const viewHeight = 2 * distance * Math.tan(THREE.MathUtils.degToRad(camera.fov / 2));
    const unitsPerPixel = viewHeight / renderer.getSize(viewSize).y;
    const radius = Math.max(nodeRadius * RADIUS_FACTOR, MIN_RADIUS_PX * unitsPerPixel);
    mark.scale.setScalar(2 * radius / mesh.scale.x);
    mark.updateMatrixWorld(true);
  };
  return mark;
}
