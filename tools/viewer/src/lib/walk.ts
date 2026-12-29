// The user's walk through the graph, one selected node at a time. Pure
// functions; the store keeps the current walk.

import type { NodeId } from '@/types';
import {
  neighborhoodOf, oppositeOf, type BySide, type FocusFilters, type GraphIndex,
  type Neighbor, type Neighborhood, type Side,
} from '@/lib/focusGraph';

export interface Walk {
  // trail holds the nodes of the walk from left to right. Walking back moves
  // along it, so any number of steps can be undone in the other direction.
  trail: ReadonlyArray<NodeId>;
  at: number;
  // side is where the user is heading. The up and down keys act on it.
  side: Side;
  // picked is the neighbor the user has highlighted on each side.
  picked: Partial<BySide<NodeId>>;
  // arrived is the side the last step went to, null for a new selection.
  arrived: Side | null;
}

export const startWalk = (id: NodeId): Walk =>
  ({ trail: [id], at: 0, side: 'out', picked: {}, arrived: null });

export const centerOf = (walk: Walk): NodeId => walk.trail[walk.at];

// walkedNeighbors returns the nodes before and after the current one.
const walkedNeighbors = ({ trail, at }: Walk): Partial<BySide<NodeId>> =>
  ({ in: trail[at - 1], out: trail[at + 1] });

// stepTo makes a neighbor the current node. A step along the trail keeps the
// trail and the heading, so that a user who looks at one neighbor and returns
// goes on to the next one with the down key. A step elsewhere replaces the part
// of the trail on that side.
export function stepTo(walk: Walk, side: Side, id: NodeId): Walk {
  const { trail, at } = walk;
  const isBack = walkedNeighbors(walk)[side] === id;
  const next = side === 'out'
    ? { trail: isBack ? trail : [...trail.slice(0, at + 1), id], at: at + 1 }
    : { trail: isBack ? trail : [id, ...trail.slice(at)], at: isBack ? at - 1 : 0 };
  return { ...next, side: isBack ? walk.side : side, picked: {}, arrived: side };
}

export const pick = (walk: Walk, side: Side, id: NodeId): Walk =>
  ({ ...walk, side, picked: { ...walk.picked, [side]: id } });

// candidateIndex is the highlighted neighbor of a side: the one the user has
// picked, else the one they came from, else the first. It is -1 on an empty side.
function candidateIndex(walk: Walk, side: Side, neighbors: ReadonlyArray<Neighbor>): number {
  const wanted = walk.picked[side] ?? walkedNeighbors(walk)[side];
  const index = neighbors.findIndex(n => n.node.id === wanted);
  return index >= 0 ? index : Math.min(0, neighbors.length - 1);
}

// activeSide is the side the user is heading to, or the other one if that is
// empty.
function activeSide(walk: Walk, sides: BySide<ReadonlyArray<Neighbor>>): Side {
  const other = oppositeOf(walk.side);
  return sides[walk.side].length === 0 && sides[other].length > 0 ? other : walk.side;
}

// FocusState is everything the focus view shows, before it gets positions.
export interface FocusState {
  walk: Walk;
  centerId: NodeId;
  // neighborhood is null while the neighbors are loading.
  neighborhood: Neighborhood | null;
  side: Side;
  candidates: BySide<number>;
  // cameFrom is the node the last step left, null after any other selection.
  cameFrom: NodeId | null;
}

export type FocusInputs = GraphIndex & FocusFilters & { walk: Walk | null };

export function focusStateOf(inputs: FocusInputs): FocusState | null {
  const { walk } = inputs;
  if (!walk) return null;
  const centerId = centerOf(walk);
  const neighborhood = neighborhoodOf(centerId, inputs, inputs, walkedNeighbors(walk));
  const sides = neighborhood?.sides ?? { in: [], out: [] };
  return {
    walk, centerId, neighborhood,
    side: activeSide(walk, sides),
    candidates: {
      in: candidateIndex(walk, 'in', sides.in),
      out: candidateIndex(walk, 'out', sides.out),
    },
    cameFrom: (walk.arrived && walkedNeighbors(walk)[oppositeOf(walk.arrived)]) ?? null,
  };
}
