import assert from 'node:assert/strict';
import test from 'node:test';
import {
  flowHasInvalidEdgesOrCycle,
  flowsDifferIncludingPositions,
  flowsMeaningfullyDiffer,
  threeWayMergeFlows,
} from '../src/brain/circuits/flowDraftMerge.ts';
import type { FlowSpec } from '../src/brain/types.ts';

function makeBaseFlow(): FlowSpec {
  return {
    id: '10-incidents',
    name: 'Incidents Triage',
    enabled: true,
    priority: 10,
    nodes: [
      {
        id: 'n_trigger',
        type: 'trigger',
        label: 'Slack Input',
        position: { x: 80, y: 180 },
        config: { workspaces: ['*'] },
      },
      {
        id: 'n_gate',
        type: 'gate',
        label: 'Relevant?',
        position: { x: 360, y: 180 },
        config: { all: [{ signal: 'is_relevant', op: '>=', value: 0.5 }] },
      },
      {
        id: 'n_outbox',
        type: 'outbox',
        label: 'Oversee',
        position: { x: 640, y: 180 },
        config: { default_policy: 'oversee' },
      },
    ],
    edges: [
      { id: 'e1', from: 'n_trigger', to: 'n_gate' },
      { id: 'e2', from: 'n_gate', to: 'n_outbox' },
    ],
  };
}

test('flowsMeaningfullyDiffer ignores positions and key ordering while flowsDifferIncludingPositions detects drags', () => {
  const a = makeBaseFlow();
  const b = makeBaseFlow();
  b.nodes[1].position = { x: 520, y: 310 };
  b.nodes[2].config = { default_policy: 'oversee' };

  assert.equal(flowsMeaningfullyDiffer(a, b), false);
  assert.equal(flowsDifferIncludingPositions(a, b), true);
});

test('threeWayMergeFlows cleanly merges concurrent user node addition/drag with AI gate update and new node', () => {
  const base = makeBaseFlow();

  // User manually adds n_ctx and drags n_outbox while AI is running
  const local = makeBaseFlow();
  local.nodes.push({
    id: 'n_ctx',
    type: 'context',
    label: 'Context Docs',
    position: { x: 220, y: 340 },
    config: { files: ['identity.md'] },
  });
  local.edges.push({ id: 'e_user', from: 'n_trigger', to: 'n_ctx' });
  local.nodes[2].position = { x: 880, y: 210 };

  // AI updates n_gate threshold and adds n_agent
  const remote = makeBaseFlow();
  remote.nodes[1].config = { all: [{ signal: 'is_relevant', op: '>=', value: 0.35 }] };
  remote.nodes.push({
    id: 'n_agent',
    type: 'agent',
    label: 'SRE Agent',
    position: { x: 640, y: 340 },
    config: { agent_id: 'planner' },
  });
  remote.edges.push({ id: 'e_ai_1', from: 'n_gate', to: 'n_agent' });
  remote.edges.push({ id: 'e_ai_2', from: 'n_agent', to: 'n_outbox' });

  const res = threeWayMergeFlows(base, local, remote);
  assert.equal(res.status, 'clean');
  if (res.status !== 'clean') return;

  const ids = new Set(res.merged.nodes.map((n) => n.id));
  assert.equal(ids.has('n_ctx'), true, 'preserved user-added node');
  assert.equal(ids.has('n_agent'), true, 'included AI-added node');

  const mergedGate = res.merged.nodes.find((n) => n.id === 'n_gate')!;
  assert.deepEqual(mergedGate.config, {
    all: [{ signal: 'is_relevant', op: '>=', value: 0.35 }],
  });

  const mergedOutbox = res.merged.nodes.find((n) => n.id === 'n_outbox')!;
  assert.deepEqual(mergedOutbox.position, { x: 880, y: 210 }, 'preserved user drag position');
  assert.equal(flowHasInvalidEdgesOrCycle(res.merged), null);
});

test('threeWayMergeFlows flags conflict when user and AI edit the same node differently', () => {
  const base = makeBaseFlow();
  const local = makeBaseFlow();
  const remote = makeBaseFlow();

  local.nodes[1].label = 'User Gate Label';
  remote.nodes[1].label = 'AI Gate Label';

  const res = threeWayMergeFlows(base, local, remote);
  assert.equal(res.status, 'conflict');
  if (res.status === 'conflict') {
    assert.ok(res.conflicts.some((c) => c.includes('User Gate Label')));
  }
});

test('threeWayMergeFlows flags conflict when user deletes a node that AI edited or wired to', () => {
  const base = makeBaseFlow();
  const local = makeBaseFlow();
  const remote = makeBaseFlow();

  // User deletes n_gate and connects trigger directly to outbox
  local.nodes = local.nodes.filter((n) => n.id !== 'n_gate');
  local.edges = [{ id: 'e_direct', from: 'n_trigger', to: 'n_outbox' }];

  // AI edits n_gate threshold
  remote.nodes[1].config = { all: [{ signal: 'is_relevant', op: '>=', value: 0.25 }] };

  const res = threeWayMergeFlows(base, local, remote);
  assert.equal(res.status, 'conflict');
});

test('threeWayMergeFlows detects DAG cycle created by combining local and remote edges', () => {
  const base: FlowSpec = {
    id: 'cycle-check',
    name: 'Cycle Check',
    enabled: true,
    priority: 20,
    nodes: [
      { id: 'n_t', type: 'trigger', label: 'T', position: { x: 0, y: 0 }, config: {} },
      { id: 'n_a', type: 'gate', label: 'A', position: { x: 100, y: 0 }, config: {} },
      { id: 'n_b', type: 'gate', label: 'B', position: { x: 200, y: 0 }, config: {} },
    ],
    edges: [{ id: 'e0', from: 'n_t', to: 'n_a' }],
  };

  const local = JSON.parse(JSON.stringify(base)) as FlowSpec;
  local.edges.push({ id: 'e_ab', from: 'n_a', to: 'n_b' });

  const remote = JSON.parse(JSON.stringify(base)) as FlowSpec;
  remote.edges.push({ id: 'e_ba', from: 'n_b', to: 'n_a' });

  const res = threeWayMergeFlows(base, local, remote);
  assert.equal(res.status, 'conflict');
  if (res.status === 'conflict') {
    assert.ok(res.conflicts.some((c) => c.includes('ciclo')));
  }
});

test('threeWayMergeFlows preserves both user node move and AI layout move when node contents are unchanged', () => {
  const base = makeBaseFlow();
  const local = makeBaseFlow();
  const remote = makeBaseFlow();

  // User moves n_trigger; AI rearranges n_outbox without changing any node content
  local.nodes[0].position = { x: 120, y: 260 };
  remote.nodes[2].position = { x: 760, y: 300 };

  const res = threeWayMergeFlows(base, local, remote);
  assert.equal(res.status, 'clean');
  if (res.status !== 'clean') return;

  assert.deepEqual(
    res.merged.nodes.find((n) => n.id === 'n_trigger')!.position,
    { x: 120, y: 260 },
    'preserved user node move',
  );
  assert.deepEqual(
    res.merged.nodes.find((n) => n.id === 'n_outbox')!.position,
    { x: 760, y: 300 },
    'preserved AI layout move on untouched node',
  );
});

test('threeWayMergeFlows preserves parallel edges with distinct IDs and labels during concurrent node moves and edits', () => {
  const base = makeBaseFlow();
  base.edges = [
    { id: 'e1', from: 'n_trigger', to: 'n_gate' },
    { id: 'e2_urgent', from: 'n_gate', to: 'n_outbox', label: 'urgent' },
    { id: 'e2_digest', from: 'n_gate', to: 'n_outbox', label: 'digest' },
  ];

  const local = JSON.parse(JSON.stringify(base)) as FlowSpec;
  local.nodes[0].position = { x: 140, y: 240 };

  const remote = JSON.parse(JSON.stringify(base)) as FlowSpec;
  remote.nodes[2].position = { x: 780, y: 260 };

  const res = threeWayMergeFlows(base, local, remote);
  assert.equal(res.status, 'clean');
  if (res.status !== 'clean') return;

  const parallel = res.merged.edges.filter(
    (e) => e.from === 'n_gate' && e.to === 'n_outbox',
  );
  assert.equal(parallel.length, 2, 'both parallel edges preserved');
  assert.deepEqual(
    parallel.map((e) => ({ id: e.id, label: e.label })),
    [
      { id: 'e2_urgent', label: 'urgent' },
      { id: 'e2_digest', label: 'digest' },
    ],
  );
});

test('threeWayMergeFlows flags conflict when both user and AI modify parallel edges differently', () => {
  const base = makeBaseFlow();
  base.edges = [
    { id: 'e1', from: 'n_trigger', to: 'n_gate' },
    { id: 'e2_a', from: 'n_gate', to: 'n_outbox', label: 'urgent' },
    { id: 'e2_b', from: 'n_gate', to: 'n_outbox', label: 'digest' },
  ];

  const local = JSON.parse(JSON.stringify(base)) as FlowSpec;
  local.edges[2].label = 'weekly-digest';

  const remote = JSON.parse(JSON.stringify(base)) as FlowSpec;
  remote.edges = remote.edges.filter((e) => e.id !== 'e2_b');

  const res = threeWayMergeFlows(base, local, remote);
  assert.equal(res.status, 'conflict');
});
