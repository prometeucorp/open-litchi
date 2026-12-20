import type { EdgeSpec, FlowSpec, NodeSpec } from '../types';

function isPlainObject(val: unknown): val is Record<string, unknown> {
  return typeof val === 'object' && val !== null && !Array.isArray(val);
}

export function stableStringify(val: unknown): string {
  if (val === null || val === undefined) {
    return 'null';
  }
  if (typeof val === 'number' || typeof val === 'boolean' || typeof val === 'string') {
    return JSON.stringify(val);
  }
  if (Array.isArray(val)) {
    return `[${val.map((item) => stableStringify(item)).join(',')}]`;
  }
  if (isPlainObject(val)) {
    const keys = Object.keys(val)
      .filter((k) => val[k] !== undefined)
      .sort();
    return `{${keys.map((k) => `${JSON.stringify(k)}:${stableStringify(val[k])}`).join(',')}}`;
  }
  return JSON.stringify(String(val));
}

export function cloneNodeSpec(node: NodeSpec): NodeSpec {
  return {
    ...node,
    position: { x: node.position.x, y: node.position.y },
    config: JSON.parse(JSON.stringify(node.config || {})) as Record<string, unknown>,
  };
}

export function cloneEdgeSpec(edge: EdgeSpec): EdgeSpec {
  return { ...edge };
}

export function cloneFlowSpec(flow: FlowSpec): FlowSpec {
  return {
    ...flow,
    nodes: flow.nodes.map(cloneNodeSpec),
    edges: flow.edges.map(cloneEdgeSpec),
  };
}

export function nodeSemanticSignature(node: NodeSpec): string {
  return stableStringify({
    type: (node.type || '').trim(),
    label: (node.label || '').trim(),
    config: node.config || {},
  });
}

export function nodePositionSignature(node: NodeSpec): string {
  return `${Math.round(node.position.x)},${Math.round(node.position.y)}`;
}

export function edgePairKey(edge: Pick<EdgeSpec, 'from' | 'to'>): string {
  return `${edge.from.trim()}->${edge.to.trim()}`;
}

function edgeSemanticSignature(edge: EdgeSpec): string {
  return `${edgePairKey(edge)}::${(edge.label || '').trim()}`;
}

/**
 * Compares two FlowSpecs semantically (metadata, nodes, and edges), ignoring
 * node (x, y) canvas coordinates, raw_yaml formatting, and updated_at timestamps.
 */
export function flowsMeaningfullyDiffer(a: FlowSpec, b: FlowSpec): boolean {
  if (
    (a.name || '').trim() !== (b.name || '').trim() ||
    (a.description || '').trim() !== (b.description || '').trim() ||
    Boolean(a.enabled) !== Boolean(b.enabled) ||
    a.priority !== b.priority
  ) {
    return true;
  }

  if (a.nodes.length !== b.nodes.length || a.edges.length !== b.edges.length) {
    return true;
  }

  const aNodes = new Map<string, string>();
  for (const n of a.nodes) {
    aNodes.set(n.id, nodeSemanticSignature(n));
  }
  for (const n of b.nodes) {
    if (aNodes.get(n.id) !== nodeSemanticSignature(n)) {
      return true;
    }
  }

  const sigsA = a.edges.map(edgeSemanticSignature).sort();
  const sigsB = b.edges.map(edgeSemanticSignature).sort();
  for (let i = 0; i < sigsA.length; i++) {
    if (sigsA[i] !== sigsB[i]) {
      return true;
    }
  }

  return false;
}

/**
 * Compares two FlowSpecs including node (x, y) canvas positions.
 */
export function flowsDifferIncludingPositions(a: FlowSpec, b: FlowSpec): boolean {
  if (flowsMeaningfullyDiffer(a, b)) {
    return true;
  }
  const aPos = new Map<string, string>();
  for (const n of a.nodes) {
    aPos.set(n.id, nodePositionSignature(n));
  }
  for (const n of b.nodes) {
    if (aPos.get(n.id) !== nodePositionSignature(n)) {
      return true;
    }
  }
  return false;
}

/**
 * Validates that all edges reference existing nodes, never target a trigger node,
 * contain no self-loops, and form a strict DAG without cycles.
 */
export function flowHasInvalidEdgesOrCycle(
  flow: Pick<FlowSpec, 'nodes' | 'edges'>,
): string | null {
  const nodeById = new Map<string, NodeSpec>();
  for (const n of flow.nodes) {
    nodeById.set(n.id, n);
  }

  const inDegree = new Map<string, number>();
  const adj = new Map<string, string[]>();
  for (const n of flow.nodes) {
    inDegree.set(n.id, 0);
    adj.set(n.id, []);
  }

  for (const e of flow.edges) {
    if (!nodeById.has(e.from) || !nodeById.has(e.to)) {
      return `conexão "${e.from} → ${e.to}" referencia nó inexistente`;
    }
    if (e.from === e.to) {
      return `auto-conexão em "${e.from}"`;
    }
    const target = nodeById.get(e.to);
    if (target?.type === 'trigger') {
      return `conexão inválida para bloco Trigger "${target.label || e.to}"`;
    }
    adj.get(e.from)!.push(e.to);
    inDegree.set(e.to, (inDegree.get(e.to) ?? 0) + 1);
  }

  const queue: string[] = [];
  for (const [id, deg] of inDegree.entries()) {
    if (deg === 0) {
      queue.push(id);
    }
  }

  let visited = 0;
  while (queue.length > 0) {
    const cur = queue.shift()!;
    visited += 1;
    for (const next of adj.get(cur) || []) {
      const nextDeg = (inDegree.get(next) ?? 0) - 1;
      inDegree.set(next, nextDeg);
      if (nextDeg === 0) {
        queue.push(next);
      }
    }
  }

  if (visited !== flow.nodes.length) {
    return 'combinação de conexões criaria um ciclo no fluxo';
  }
  return null;
}

export type ThreeWayFlowMergeResult =
  | {
      status: 'clean';
      merged: FlowSpec;
    }
  | {
      status: 'conflict';
      conflicts: string[];
    };

/**
 * Performs a 3-way structural DAG merge between:
 * - `base`: the flow snapshot last sent/synced to the chat session
 * - `local`: the user's current live canvas (including edits made while the agent worked)
 * - `remote`: the incoming AI draft flow
 *
 * Non-conflicting edits (e.g. user adds/edits/moves one node while AI adds/edits another)
 * merge cleanly. Overlapping conflicting edits return `{ status: 'conflict', conflicts }`
 * so the caller never silently overwrites newer user work.
 */
export function threeWayMergeFlows(
  base: FlowSpec,
  local: FlowSpec,
  remote: FlowSpec,
): ThreeWayFlowMergeResult {
  if (!flowsDifferIncludingPositions(base, local)) {
    return {
      status: 'clean',
      merged: {
        ...cloneFlowSpec(remote),
        id: local.id,
        raw_yaml: undefined,
        updated_at: local.updated_at,
      },
    };
  }

  if (!flowsDifferIncludingPositions(local, remote)) {
    return {
      status: 'clean',
      merged: {
        ...cloneFlowSpec(local),
        raw_yaml: undefined,
      },
    };
  }

  const conflicts: string[] = [];

  const mergeScalar = <T>(
    baseVal: T,
    localVal: T,
    remoteVal: T,
    label: string,
  ): T => {
    const localChanged = localVal !== baseVal;
    const remoteChanged = remoteVal !== baseVal;
    if (localChanged && remoteChanged && localVal !== remoteVal) {
      conflicts.push(label);
      return localVal;
    }
    return remoteChanged ? remoteVal : localVal;
  };

  const mergedName = mergeScalar(
    (base.name || '').trim(),
    (local.name || '').trim(),
    (remote.name || '').trim(),
    'nome do fluxo',
  );
  const mergedDescRaw = mergeScalar(
    (base.description || '').trim(),
    (local.description || '').trim(),
    (remote.description || '').trim(),
    'descrição do fluxo',
  );
  const mergedEnabled = mergeScalar(
    Boolean(base.enabled),
    Boolean(local.enabled),
    Boolean(remote.enabled),
    'status ativo do fluxo',
  );
  const mergedPriority = mergeScalar(
    base.priority,
    local.priority,
    remote.priority,
    'prioridade do fluxo',
  );

  const baseNodes = new Map(base.nodes.map((n) => [n.id, n]));
  const localNodes = new Map(local.nodes.map((n) => [n.id, n]));
  const remoteNodes = new Map(remote.nodes.map((n) => [n.id, n]));

  const orderedNodeIds: string[] = [];
  const seenNodeIds = new Set<string>();
  for (const n of [...remote.nodes, ...local.nodes, ...base.nodes]) {
    if (!seenNodeIds.has(n.id)) {
      seenNodeIds.add(n.id);
      orderedNodeIds.push(n.id);
    }
  }

  const mergedNodes: NodeSpec[] = [];
  for (const id of orderedNodeIds) {
    const b = baseNodes.get(id);
    const l = localNodes.get(id);
    const r = remoteNodes.get(id);

    if (!b) {
      if (l && !r) {
        mergedNodes.push(cloneNodeSpec(l));
      } else if (!l && r) {
        mergedNodes.push(cloneNodeSpec(r));
      } else if (l && r) {
        if (nodeSemanticSignature(l) === nodeSemanticSignature(r)) {
          mergedNodes.push(cloneNodeSpec(l));
        } else {
          conflicts.push(`nó "${l.label || id}" criado simultaneamente`);
        }
      }
      continue;
    }

    // Node existed in base
    if (!l && !r) {
      continue;
    }
    if (!l && r) {
      if (nodeSemanticSignature(r) === nodeSemanticSignature(b)) {
        // User deleted an untouched node -> keep deleted
        continue;
      }
      conflicts.push(`nó "${r.label || id}" removido no canvas e editado pela IA`);
      continue;
    }
    if (l && !r) {
      const localEdited =
        nodeSemanticSignature(l) !== nodeSemanticSignature(b) ||
        nodePositionSignature(l) !== nodePositionSignature(b);
      if (!localEdited) {
        // AI deleted an untouched node -> keep deleted
        continue;
      }
      conflicts.push(`nó "${l.label || id}" editado no canvas e removido pela IA`);
      continue;
    }

    // Both l and r exist
    const lNode = l!;
    const rNode = r!;
    const bSem = nodeSemanticSignature(b);
    const lSem = nodeSemanticSignature(lNode);
    const rSem = nodeSemanticSignature(rNode);
    const localContentChanged = lSem !== bSem;
    const remoteContentChanged = rSem !== bSem;

    if (localContentChanged && remoteContentChanged && lSem !== rSem) {
      conflicts.push(`nó "${lNode.label || id}" editado no canvas e pela IA`);
      continue;
    }

    const chosenContent = remoteContentChanged ? cloneNodeSpec(rNode) : cloneNodeSpec(lNode);
    const localPosChanged = nodePositionSignature(lNode) !== nodePositionSignature(b);
    const remotePosChanged = nodePositionSignature(rNode) !== nodePositionSignature(b);
    chosenContent.position = localPosChanged
      ? { ...lNode.position }
      : remotePosChanged
        ? { ...rNode.position }
        : { ...lNode.position };

    mergedNodes.push(chosenContent);
  }

  const mergedNodeIdSet = new Set(mergedNodes.map((n) => n.id));

  const groupEdgesByPair = (edges: EdgeSpec[]): Map<string, EdgeSpec[]> => {
    const map = new Map<string, EdgeSpec[]>();
    for (const e of edges) {
      const key = edgePairKey(e);
      const bucket = map.get(key);
      if (bucket) {
        bucket.push(e);
      } else {
        map.set(key, [e]);
      }
    }
    return map;
  };

  const baseEdgesByPair = groupEdgesByPair(base.edges);
  const localEdgesByPair = groupEdgesByPair(local.edges);
  const remoteEdgesByPair = groupEdgesByPair(remote.edges);

  const orderedEdgeKeys: string[] = [];
  const seenEdgeKeys = new Set<string>();
  for (const e of [...remote.edges, ...local.edges, ...base.edges]) {
    const key = edgePairKey(e);
    if (!seenEdgeKeys.has(key)) {
      seenEdgeKeys.add(key);
      orderedEdgeKeys.push(key);
    }
  }

  const mergedEdges: EdgeSpec[] = [];
  const usedEdgeIds = new Set<string>();
  const pushMergedEdge = (edge: EdgeSpec) => {
    const copy = cloneEdgeSpec(edge);
    if (!copy.id || usedEdgeIds.has(copy.id)) {
      let suffix = 1;
      let candidate = `e_${copy.from}_${copy.to}`;
      while (usedEdgeIds.has(candidate)) {
        suffix += 1;
        candidate = `e_${copy.from}_${copy.to}_${suffix}`;
      }
      copy.id = candidate;
    }
    usedEdgeIds.add(copy.id);
    mergedEdges.push(copy);
  };

  const exactEdgeListSig = (list: EdgeSpec[]): string =>
    JSON.stringify(list.map((e) => `${e.id}\u0000${(e.label || '').trim()}`).sort());

  const semanticEdgeLabelSig = (list: EdgeSpec[]): string =>
    JSON.stringify(list.map((e) => (e.label || '').trim()).sort());

  for (const key of orderedEdgeKeys) {
    const bList = baseEdgesByPair.get(key) ?? [];
    const lList = localEdgesByPair.get(key) ?? [];
    const rList = remoteEdgesByPair.get(key) ?? [];

    // Multi-edge / parallel-edge pair handling: preserves every distinct parallel edge ID & label.
    if (bList.length > 1 || lList.length > 1 || rList.length > 1) {
      const localPairChanged = exactEdgeListSig(lList) !== exactEdgeListSig(bList);
      const remotePairChanged =
        exactEdgeListSig(rList) !== exactEdgeListSig(bList) &&
        semanticEdgeLabelSig(rList) !== semanticEdgeLabelSig(bList);

      const sampleEdge = lList[0] ?? rList[0] ?? bList[0];
      const pairDisplay = sampleEdge
        ? `${sampleEdge.from} → ${sampleEdge.to}`
        : key;

      if (localPairChanged && remotePairChanged) {
        if (semanticEdgeLabelSig(lList) !== semanticEdgeLabelSig(rList)) {
          conflicts.push(`conexões "${pairDisplay}" editadas simultaneamente`);
          continue;
        }
      }

      const chosenList = remotePairChanged && !localPairChanged ? rList : lList;
      for (const edge of chosenList) {
        if (!mergedNodeIdSet.has(edge.from) || !mergedNodeIdSet.has(edge.to)) {
          conflicts.push(
            remotePairChanged && !localPairChanged
              ? `conexão "${edge.from} → ${edge.to}" da IA ligada a nó removido no canvas`
              : `conexão "${edge.from} → ${edge.to}" ligada a nó removido pela IA`,
          );
        } else {
          pushMergedEdge(edge);
        }
      }
      continue;
    }

    const b = bList[0];
    const l = lList[0];
    const r = rList[0];

    if (!b) {
      if (l && !r) {
        if (!mergedNodeIdSet.has(l.from) || !mergedNodeIdSet.has(l.to)) {
          conflicts.push(`conexão "${l.from} → ${l.to}" ligada a nó removido pela IA`);
        } else {
          pushMergedEdge(l);
        }
      } else if (!l && r) {
        if (!mergedNodeIdSet.has(r.from) || !mergedNodeIdSet.has(r.to)) {
          conflicts.push(`conexão "${r.from} → ${r.to}" da IA ligada a nó removido no canvas`);
        } else {
          pushMergedEdge(r);
        }
      } else if (l && r) {
        if ((l.label || '').trim() === (r.label || '').trim()) {
          if (mergedNodeIdSet.has(l.from) && mergedNodeIdSet.has(l.to)) {
            pushMergedEdge(l);
          } else {
            conflicts.push(`conexão "${l.from} → ${l.to}"`);
          }
        } else {
          conflicts.push(`conexão "${l.from} → ${l.to}" editada simultaneamente`);
        }
      }
      continue;
    }

    // Edge existed in base
    if (!l && !r) {
      continue;
    }
    const bLabel = (b.label || '').trim();
    if (!l && r) {
      if ((r.label || '').trim() === bLabel) {
        continue;
      }
      conflicts.push(`conexão "${r.from} → ${r.to}" removida no canvas e editada pela IA`);
      continue;
    }
    if (l && !r) {
      if ((l.label || '').trim() === bLabel) {
        continue;
      }
      conflicts.push(`conexão "${l.from} → ${l.to}" editada no canvas e removida pela IA`);
      continue;
    }

    const lEdge = l!;
    const rEdge = r!;
    const lLabel = (lEdge.label || '').trim();
    const rLabel = (rEdge.label || '').trim();
    const localLabelChanged = lLabel !== bLabel;
    const remoteLabelChanged = rLabel !== bLabel;

    if (localLabelChanged && remoteLabelChanged && lLabel !== rLabel) {
      conflicts.push(`conexão "${lEdge.from} → ${lEdge.to}" editada simultaneamente`);
      continue;
    }
    if (!mergedNodeIdSet.has(lEdge.from) || !mergedNodeIdSet.has(lEdge.to)) {
      continue;
    }
    pushMergedEdge(remoteLabelChanged ? rEdge : lEdge);
  }

  if (conflicts.length === 0) {
    const dagErr = flowHasInvalidEdgesOrCycle({
      nodes: mergedNodes,
      edges: mergedEdges,
    });
    if (dagErr) {
      conflicts.push(dagErr);
    }
  }

  if (conflicts.length > 0) {
    return {
      status: 'conflict',
      conflicts,
    };
  }

  return {
    status: 'clean',
    merged: {
      id: local.id,
      name: mergedName || local.name,
      description: mergedDescRaw || undefined,
      enabled: mergedEnabled,
      priority: mergedPriority,
      nodes: mergedNodes,
      edges: mergedEdges,
      raw_yaml: undefined,
      updated_at: local.updated_at,
    },
  };
}
