import { normalizeFlowSpec } from './api';
import type { AgentSpec, FlowSpec } from './types';

function isRecord(val: unknown): val is Record<string, unknown> {
  return typeof val === 'object' && val !== null && !Array.isArray(val);
}

function yamlScalar(val: unknown): string {
  if (val === null || val === undefined) return '""';
  if (typeof val === 'boolean') return val ? 'true' : 'false';
  if (typeof val === 'number') return Number.isFinite(val) ? String(val) : '0';
  return JSON.stringify(String(val));
}

function isSimpleId(val: string): boolean {
  return /^[a-zA-Z0-9._-]+$/.test(val);
}

function yamlKey(key: string): string {
  return isSimpleId(key) ? key : JSON.stringify(key);
}

function serializeYamlValue(val: unknown, indent: number): string {
  const pad = ' '.repeat(indent);
  if (val === null || val === undefined) return 'null';
  if (typeof val === 'boolean' || typeof val === 'number' || typeof val === 'string') {
    return yamlScalar(val);
  }
  if (Array.isArray(val)) {
    if (val.length === 0) return '[]';
    const allScalars = val.every(
      (item) =>
        typeof item === 'string' || typeof item === 'number' || typeof item === 'boolean',
    );
    if (allScalars && val.length <= 6) {
      return `[${val.map((v) => yamlScalar(v)).join(', ')}]`;
    }
    return (
      '\n' +
      val
        .map((item) => {
          if (item && typeof item === 'object' && !Array.isArray(item)) {
            const pairs = Object.entries(item as Record<string, unknown>)
              .filter(([, v]) => v !== undefined)
              .map(([k, v]) => `${yamlKey(k)}: ${yamlScalar(v)}`)
              .join(', ');
            return `${pad}- { ${pairs} }`;
          }
          return `${pad}- ${yamlScalar(item)}`;
        })
        .join('\n')
    );
  }
  if (typeof val === 'object') {
    const entries = Object.entries(val as Record<string, unknown>).filter(
      ([, v]) => v !== undefined,
    );
    if (entries.length === 0) return '{}';
    return (
      '\n' +
      entries
        .map(([k, v]) => {
          const rendered = serializeYamlValue(v, indent + 2);
          if (rendered.startsWith('\n')) {
            return `${pad}${yamlKey(k)}:${rendered}`;
          }
          return `${pad}${yamlKey(k)}: ${rendered}`;
        })
        .join('\n')
    );
  }
  return yamlScalar(String(val));
}

export function serializeFlowToYaml(flow: FlowSpec): string {
  const lines: string[] = [];
  lines.push(`id: ${isSimpleId(flow.id) ? flow.id : JSON.stringify(flow.id)}`);
  lines.push(`name: ${JSON.stringify(flow.name)}`);
  if (flow.description) {
    lines.push(`description: ${JSON.stringify(flow.description)}`);
  }
  lines.push(`enabled: ${flow.enabled ? 'true' : 'false'}`);
  lines.push(`priority: ${Math.round(flow.priority)}`);
  lines.push('');
  lines.push('nodes:');
  for (const n of flow.nodes) {
    lines.push(`  - id: ${isSimpleId(n.id) ? n.id : JSON.stringify(n.id)}`);
    lines.push(`    type: ${n.type}`);
    lines.push(`    label: ${JSON.stringify(n.label)}`);
    lines.push(
      `    position: { x: ${Math.round(n.position.x)}, y: ${Math.round(n.position.y)} }`,
    );
    const cfgEntries = Object.entries(n.config || {}).filter(([, v]) => v !== undefined);
    if (cfgEntries.length === 0) {
      lines.push('    config: {}');
    } else {
      const renderedCfg = serializeYamlValue(n.config, 6);
      lines.push(`    config:${renderedCfg}`);
    }
  }
  lines.push('');
  lines.push('edges:');
  if (flow.edges.length === 0) {
    lines.push('  []');
  } else {
    for (const e of flow.edges) {
      const lblPart = e.label ? `, label: ${JSON.stringify(e.label)}` : '';
      lines.push(
        `  - { id: ${JSON.stringify(e.id)}, from: ${JSON.stringify(e.from)}, to: ${JSON.stringify(e.to)}${lblPart} }`,
      );
    }
  }
  return lines.join('\n') + '\n';
}

/* ============================================================================
   Full Indentation-Aware YAML Document Parser (Maps, Sequences, Inline Flow,
   Comments, and Multi-Line Block Scalars)
   ============================================================================ */

function stripQuotes(raw: string): string {
  const t = raw.trim();
  if (
    t.length >= 2 &&
    ((t.startsWith('"') && t.endsWith('"')) || (t.startsWith("'") && t.endsWith("'")))
  ) {
    if (t.startsWith('"')) {
      try {
        return JSON.parse(t) as string;
      } catch {
        return t.slice(1, -1);
      }
    }
    return t.slice(1, -1).replace(/''/g, "'");
  }
  return t;
}

function stripInlineComment(line: string): string {
  let inSingle = false;
  let inDouble = false;
  for (let i = 0; i < line.length; i++) {
    const ch = line[i];
    if (inDouble) {
      if (ch === '\\') {
        i++;
      } else if (ch === '"') {
        inDouble = false;
      }
      continue;
    }
    if (inSingle) {
      if (ch === "'" && line[i + 1] === "'") {
        i++;
      } else if (ch === "'") {
        inSingle = false;
      }
      continue;
    }
    if (ch === '"') {
      inDouble = true;
    } else if (ch === "'") {
      inSingle = true;
    } else if (ch === '#' && (i === 0 || line[i - 1] === ' ' || line[i - 1] === '\t')) {
      return line.slice(0, i).trimEnd();
    }
  }
  return line.trimEnd();
}

function splitTopLevel(inner: string, delimiter: string): string[] {
  const parts: string[] = [];
  let start = 0;
  let depthBracket = 0;
  let depthBrace = 0;
  let inSingle = false;
  let inDouble = false;

  for (let i = 0; i < inner.length; i++) {
    const ch = inner[i];
    if (inDouble) {
      if (ch === '\\') i++;
      else if (ch === '"') inDouble = false;
      continue;
    }
    if (inSingle) {
      if (ch === "'" && inner[i + 1] === "'") i++;
      else if (ch === "'") inSingle = false;
      continue;
    }
    if (ch === '"') inDouble = true;
    else if (ch === "'") inSingle = true;
    else if (ch === '[') depthBracket++;
    else if (ch === ']') depthBracket = Math.max(0, depthBracket - 1);
    else if (ch === '{') depthBrace++;
    else if (ch === '}') depthBrace = Math.max(0, depthBrace - 1);
    else if (ch === delimiter && depthBracket === 0 && depthBrace === 0) {
      parts.push(inner.slice(start, i));
      start = i + 1;
    }
  }
  parts.push(inner.slice(start));
  return parts;
}

function findMappingColon(text: string, allowAfterQuote = false): number {
  let depthBracket = 0;
  let depthBrace = 0;
  let inSingle = false;
  let inDouble = false;

  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (inDouble) {
      if (ch === '\\') i++;
      else if (ch === '"') inDouble = false;
      continue;
    }
    if (inSingle) {
      if (ch === "'" && text[i + 1] === "'") i++;
      else if (ch === "'") inSingle = false;
      continue;
    }
    if (ch === '"') inDouble = true;
    else if (ch === "'") inSingle = true;
    else if (ch === '[') depthBracket++;
    else if (ch === ']') depthBracket = Math.max(0, depthBracket - 1);
    else if (ch === '{') depthBrace++;
    else if (ch === '}') depthBrace = Math.max(0, depthBrace - 1);
    else if (ch === ':' && depthBracket === 0 && depthBrace === 0) {
      const next = text[i + 1];
      const prev = i > 0 ? text[i - 1] : '';
      if (
        next === undefined ||
        next === ' ' ||
        next === '\t' ||
        (allowAfterQuote && (prev === '"' || prev === "'"))
      ) {
        return i;
      }
    }
  }
  return -1;
}

function parseInlineValue(raw: string): unknown {
  const t = raw.trim();
  if (t === '') return null;
  if (t === 'true') return true;
  if (t === 'false') return false;
  if (t === 'null' || t === '~') return null;

  if (
    t.length >= 2 &&
    ((t.startsWith('"') && t.endsWith('"')) || (t.startsWith("'") && t.endsWith("'")))
  ) {
    return stripQuotes(t);
  }

  if (t.startsWith('[')) {
    if (!t.endsWith(']')) {
      throw new Error(`Lista inline não fechada em YAML: ${t}`);
    }
    const inner = t.slice(1, -1).trim();
    if (inner === '') return [];
    return splitTopLevel(inner, ',')
      .map((part) => part.trim())
      .filter((part) => part !== '')
      .map((part) => parseInlineValue(part));
  }

  if (t.startsWith('{')) {
    if (!t.endsWith('}')) {
      throw new Error(`Objeto inline não fechado em YAML: ${t}`);
    }
    const inner = t.slice(1, -1).trim();
    if (inner === '') return {};
    const obj: Record<string, unknown> = {};
    for (const rawPart of splitTopLevel(inner, ',')) {
      const part = rawPart.trim();
      if (!part) continue;
      const cIdx = findMappingColon(part, true);
      if (cIdx === -1) {
        throw new Error(`Par chave:valor inválido em objeto inline YAML: ${part}`);
      }
      const key = stripQuotes(part.slice(0, cIdx));
      const val = parseInlineValue(part.slice(cIdx + 1));
      obj[key] = val;
    }
    return obj;
  }

  if (/^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?$/.test(t)) {
    const num = Number(t);
    if (Number.isFinite(num)) return num;
  }

  return t;
}

interface YamlLineEntry {
  rawIdx: number;
  indent: number;
  content: string;
}

export function parseYamlDocument(yamlText: string): unknown {
  const rawLines = yamlText.split(/\r?\n/);
  const entries: YamlLineEntry[] = [];

  for (let i = 0; i < rawLines.length; i++) {
    const cleaned = stripInlineComment(rawLines[i]);
    const trimmed = cleaned.trim();
    if (!trimmed || trimmed === '---' || trimmed === '...') continue;
    const indent = cleaned.search(/\S/);
    entries.push({
      rawIdx: i,
      indent: indent < 0 ? 0 : indent,
      content: trimmed,
    });
  }

  if (entries.length === 0) return {};

  const readBlockScalar = (
    headerRawIdx: number,
    parentIndent: number,
    nextEntryIdx: number,
    folded: boolean,
  ): { text: string; nextIdx: number } => {
    const captured: string[] = [];
    let minBlockIndent = Infinity;
    let lastRawConsumed = headerRawIdx;

    for (let r = headerRawIdx + 1; r < rawLines.length; r++) {
      const raw = rawLines[r];
      const firstNonSpace = raw.search(/\S/);
      if (firstNonSpace === -1) {
        captured.push('');
        lastRawConsumed = r;
        continue;
      }
      if (firstNonSpace <= parentIndent) {
        break;
      }
      if (firstNonSpace < minBlockIndent) {
        minBlockIndent = firstNonSpace;
      }
      captured.push(raw);
      lastRawConsumed = r;
    }

    const sliceAt = Number.isFinite(minBlockIndent) ? minBlockIndent : parentIndent + 2;
    const dedented = captured.map((l) => (l.length >= sliceAt ? l.slice(sliceAt) : ''));
    while (dedented.length > 0 && dedented[dedented.length - 1] === '') {
      dedented.pop();
    }

    let advIdx = nextEntryIdx;
    while (advIdx < entries.length && entries[advIdx].rawIdx <= lastRawConsumed) {
      advIdx++;
    }

    return {
      text: dedented.join(folded ? ' ' : '\n'),
      nextIdx: advIdx,
    };
  };

  const assignKeyValue = (
    target: Record<string, unknown>,
    key: string,
    rest: string,
    rawIdx: number,
    keyIndent: number,
    afterIdx: number,
  ): number => {
    if (rest === '|' || rest === '|-' || rest === '|+') {
      const blk = readBlockScalar(rawIdx, keyIndent, afterIdx, false);
      target[key] = blk.text;
      return blk.nextIdx;
    }
    if (rest === '>' || rest === '>-' || rest === '>+') {
      const blk = readBlockScalar(rawIdx, keyIndent, afterIdx, true);
      target[key] = blk.text;
      return blk.nextIdx;
    }
    if (rest === '') {
      if (afterIdx < entries.length && entries[afterIdx].indent > keyIndent) {
        const child = parseBlock(afterIdx);
        target[key] = child.value;
        return child.nextIdx;
      }
      target[key] = {};
      return afterIdx;
    }
    target[key] = parseInlineValue(rest);
    return afterIdx;
  };

  const parseBlock = (startIdx: number): { value: unknown; nextIdx: number } => {
    const first = entries[startIdx];
    const baseIndent = first.indent;

    // Sequence block
    if (first.content === '-' || first.content.startsWith('- ')) {
      const arr: unknown[] = [];
      let idx = startIdx;

      while (
        idx < entries.length &&
        entries[idx].indent === baseIndent &&
        (entries[idx].content === '-' || entries[idx].content.startsWith('- '))
      ) {
        const entry = entries[idx];
        const afterDash = entry.content.slice(1);
        const trimmedAfter = afterDash.trim();

        if (trimmedAfter === '') {
          idx++;
          if (idx < entries.length && entries[idx].indent > baseIndent) {
            const child = parseBlock(idx);
            arr.push(child.value);
            idx = child.nextIdx;
          } else {
            arr.push(null);
          }
          continue;
        }

        const colonIdx =
          trimmedAfter.startsWith('{') || trimmedAfter.startsWith('[')
            ? -1
            : findMappingColon(trimmedAfter, true);

        if (colonIdx === -1) {
          arr.push(parseInlineValue(trimmedAfter));
          idx++;
          continue;
        }

        const leadSpaces = afterDash.length - afterDash.trimStart().length;
        const itemIndent = baseIndent + 1 + leadSpaces;
        const itemObj: Record<string, unknown> = {};
        const firstKey = stripQuotes(trimmedAfter.slice(0, colonIdx));
        const firstRest = trimmedAfter.slice(colonIdx + 1).trim();

        idx = assignKeyValue(
          itemObj,
          firstKey,
          firstRest,
          entry.rawIdx,
          itemIndent,
          idx + 1,
        );

        while (
          idx < entries.length &&
          entries[idx].indent === itemIndent &&
          !(entries[idx].content === '-' || entries[idx].content.startsWith('- '))
        ) {
          const sub = entries[idx];
          const subColon = findMappingColon(sub.content, true);
          if (subColon === -1) break;
          const subKey = stripQuotes(sub.content.slice(0, subColon));
          const subRest = sub.content.slice(subColon + 1).trim();
          idx = assignKeyValue(
            itemObj,
            subKey,
            subRest,
            sub.rawIdx,
            itemIndent,
            idx + 1,
          );
        }

        arr.push(itemObj);
      }

      return { value: arr, nextIdx: idx };
    }

    // Mapping block
    if (findMappingColon(first.content, true) !== -1) {
      const obj: Record<string, unknown> = {};
      let idx = startIdx;

      while (idx < entries.length && entries[idx].indent === baseIndent) {
        const entry = entries[idx];
        if (entry.content === '-' || entry.content.startsWith('- ')) break;
        const cIdx = findMappingColon(entry.content, true);
        if (cIdx === -1) break;
        const key = stripQuotes(entry.content.slice(0, cIdx));
        const rest = entry.content.slice(cIdx + 1).trim();
        idx = assignKeyValue(obj, key, rest, entry.rawIdx, baseIndent, idx + 1);
      }

      return { value: obj, nextIdx: idx };
    }

    // Scalar fallback
    return {
      value: parseInlineValue(first.content),
      nextIdx: startIdx + 1,
    };
  };

  return parseBlock(0).value;
}

export function parseFlowYamlPreview(yamlText: string, fallback: FlowSpec): FlowSpec {
  const parsed = parseYamlDocument(yamlText);
  if (!isRecord(parsed)) {
    throw new Error('O YAML do circuito deve ser um objeto com id, nodes e edges.');
  }
  const nodesRaw = parsed.nodes;
  if (!Array.isArray(nodesRaw) || nodesRaw.length === 0) {
    throw new Error("Nenhum bloco encontrado na seção 'nodes:' do YAML.");
  }

  return normalizeFlowSpec({
    ...fallback,
    ...parsed,
    id: typeof parsed.id === 'string' && parsed.id.trim() ? parsed.id.trim() : fallback.id,
    name:
      typeof parsed.name === 'string' && parsed.name.trim()
        ? parsed.name.trim()
        : fallback.name,
    raw_yaml: yamlText,
  });
}

export function serializeAgentToYaml(agent: AgentSpec): string {
  const lines: string[] = [];
  lines.push(`id: ${isSimpleId(agent.id) ? agent.id : JSON.stringify(agent.id)}`);
  lines.push(`name: ${JSON.stringify(agent.name)}`);
  lines.push(`harness: ${agent.harness}`);
  if (agent.model) lines.push(`model: ${JSON.stringify(agent.model)}`);
  if (agent.workdir) lines.push(`workdir: ${JSON.stringify(agent.workdir)}`);
  if (agent.max_turns) lines.push(`max_turns: ${agent.max_turns}`);
  if (agent.timeout_sec) lines.push(`timeout_sec: ${agent.timeout_sec}`);
  if (agent.context_files && agent.context_files.length > 0) {
    lines.push('context_files:');
    for (const f of agent.context_files) {
      lines.push(`  - ${JSON.stringify(f)}`);
    }
  }
  lines.push('system_prompt: |');
  for (const l of (agent.system_prompt || '').split('\n')) {
    lines.push(`  ${l}`);
  }
  return lines.join('\n') + '\n';
}
