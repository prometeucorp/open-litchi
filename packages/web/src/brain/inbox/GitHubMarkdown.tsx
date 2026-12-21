import { useState, type ReactNode } from 'react';
import {
  AlertCircle,
  AlertTriangle,
  Check,
  CheckCircle2,
  ChevronRight,
  CircleDot,
  Clock,
  ExternalLink,
  FileCode2,
  Flame,
  GitBranch,
  GitCommitHorizontal,
  GitPullRequest,
  Info,
  Lightbulb,
  MessageSquare,
  OctagonAlert,
  Slash,
  Sparkles,
  XCircle,
} from 'lucide-react';

export interface GitHubMarkdownProps {
  text: string;
  messageSource?: string;
  reviewCommentUrl?: string;
  className?: string;
}

const MAX_BLOCK_DEPTH = 8;
const MAX_INLINE_DEPTH = 10;

// ---------------------------------------------------------------------------
// Strict URL Sanitization (http:, https:, mailto: only)
// ---------------------------------------------------------------------------

export function sanitizeSafeLinkUrl(raw: string | undefined | null): string | null {
  if (!raw) return null;
  const decoded = decodeHtmlEntities(raw).trim();
  if (!decoded) return null;
  try {
    const parsed = new URL(decoded);
    const proto = parsed.protocol.toLowerCase();
    if (proto === 'http:' || proto === 'https:' || proto === 'mailto:') {
      return parsed.href;
    }
    return null;
  } catch {
    return null;
  }
}

export function sanitizeSafeImageUrl(raw: string | undefined | null): string | null {
  if (!raw) return null;
  const decoded = decodeHtmlEntities(raw).trim();
  if (!decoded) return null;
  try {
    const parsed = new URL(decoded);
    const proto = parsed.protocol.toLowerCase();
    if (proto === 'http:' || proto === 'https:') {
      return parsed.href;
    }
    return null;
  } catch {
    return null;
  }
}

// ---------------------------------------------------------------------------
// HTML Entity Decoding & Pre-Cleaning
// ---------------------------------------------------------------------------

const NAMED_HTML_ENTITIES: Record<string, string> = {
  amp: '&',
  lt: '<',
  gt: '>',
  quot: '"',
  apos: "'",
  nbsp: ' ',
  rarr: '→',
  larr: '←',
  harr: '↔',
  rArr: '⇒',
  mdash: '—',
  ndash: '–',
  hellip: '…',
  middot: '·',
  bull: '•',
  copy: '©',
  reg: '®',
  trade: '™',
  times: '×',
  divide: '÷',
  plusmn: '±',
  le: '≤',
  ge: '≥',
  ne: '≠',
  lsquo: '‘',
  rsquo: '’',
  ldquo: '“',
  rdquo: '”',
  ZeroWidthSpace: '',
};

export function decodeHtmlEntities(input: string): string {
  if (!input || !input.includes('&')) return input;
  return input.replace(/&(?:#(\d{1,7})|#x([0-9a-fA-F]{1,6})|([a-zA-Z][a-zA-Z0-9]{1,20}));/g, (full, dec, hex, named) => {
    if (dec !== undefined) {
      const cp = Number.parseInt(dec, 10);
      if (cp === 0x200b || cp === 0xfeff) return '';
      if (cp === 39) return "'";
      if (cp === 160) return ' ';
      if (cp >= 0x20 && cp <= 0x10ffff && (cp < 0xd800 || cp > 0xdfff)) {
        try {
          return String.fromCodePoint(cp);
        } catch {
          return full;
        }
      }
      return full;
    }
    if (hex !== undefined) {
      const cp = Number.parseInt(hex, 16);
      if (cp === 0x200b || cp === 0xfeff) return '';
      if (cp === 0x27) return "'";
      if (cp === 0xa0) return ' ';
      if (cp >= 0x20 && cp <= 0x10ffff && (cp < 0xd800 || cp > 0xdfff)) {
        try {
          return String.fromCodePoint(cp);
        } catch {
          return full;
        }
      }
      return full;
    }
    if (named !== undefined) {
      if (Object.prototype.hasOwnProperty.call(NAMED_HTML_ENTITIES, named)) {
        return NAMED_HTML_ENTITIES[named];
      }
      const lower = named.toLowerCase();
      if (Object.prototype.hasOwnProperty.call(NAMED_HTML_ENTITIES, lower)) {
        return NAMED_HTML_ENTITIES[lower];
      }
    }
    return full;
  });
}

function cleanOutsideCodeFences(raw: string): { cleaned: string; reviewCommentId?: string } {
  const normalized = (raw || '').replace(/\r\n?/g, '\n');
  let capturedCommentId: string | undefined;

  // Split into fenced code segments vs non-fenced segments so comments inside code fences stay intact.
  const lines = normalized.split('\n');
  const outSegments: Array<{ isCode: boolean; text: string }> = [];
  let buffer: string[] = [];
  let inFence = false;
  let fenceChar = '';
  let fenceLen = 0;

  const flush = (isCode: boolean) => {
    if (buffer.length > 0) {
      outSegments.push({ isCode, text: buffer.join('\n') });
      buffer = [];
    }
  };

  for (const line of lines) {
    if (!inFence) {
      const m = line.match(/^\s{0,3}(`{3,}|~{3,})/);
      if (m) {
        flush(false);
        inFence = true;
        fenceChar = m[1][0];
        fenceLen = m[1].length;
        buffer.push(line);
        continue;
      }
      buffer.push(line);
    } else {
      buffer.push(line);
      const closeRe = new RegExp(`^\\s{0,3}${fenceChar}{${fenceLen},}\\s*$`);
      if (closeRe.test(line)) {
        flush(true);
        inFence = false;
        fenceChar = '';
        fenceLen = 0;
      }
    }
  }
  flush(inFence);

  const processed = outSegments
    .map((seg) => {
      if (seg.isCode) {
        return seg.text.replace(/\u200B|\uFEFF/g, '');
      }
      let s = seg.text;
      // 1. Strip standard multiline HTML comments <!-- ... -->
      s = s.replace(/<!--[\s\S]*?-->/g, '');
      // 2. Strip malformed single-dash bot comments like <!-- kody-codereview ->
      s = s.replace(/<!--[\s\S]*?->/g, '');
      // 3. Strip dangling unclosed <!-- at end of segment
      s = s.replace(/<!--[^\n]*$/g, '');
      // 4. Strip zero-width spaces (entity & literal)
      s = s.replace(/&#8203;|&#x200b;|&ZeroWidthSpace;|\u200B|\uFEFF/gi, '');
      // 5. Extract and strip internal review_comment:<id> deduplication markers
      s = s.replace(/(?:^|\n)[ \t]*(?:🔗[ \t]*)?review_comment:(\d+)[ \t]*(?=\n|$)/gi, (_m, id: string) => {
        if (!capturedCommentId) capturedCommentId = id;
        return '\n';
      });
      s = s.replace(/🔗[ \t]*review_comment:(\d+)/gi, (_m, id: string) => {
        if (!capturedCommentId) capturedCommentId = id;
        return '';
      });
      return s;
    })
    .join('\n')
    .replace(/\n[ \t]*\n[ \t]*\n+/g, '\n\n')
    .trim();

  return { cleaned: processed, reviewCommentId: capturedCommentId };
}

// ---------------------------------------------------------------------------
// Structured GitHub Event Envelope Detection (PR, Issue, Branch, CI, Review)
// ---------------------------------------------------------------------------

interface CICheckRow {
  name: string;
  conclusion: string;
  detail?: string;
  url?: string | null;
}

type GitHubEventEnvelope =
  | {
      kind: 'pr';
      number: string;
      headBranch: string;
      baseBranch: string;
      title: string;
      body: string;
    }
  | {
      kind: 'issue';
      number: string;
      title: string;
      body: string;
    }
  | {
      kind: 'branch';
      branch: string;
      sha: string;
      title: string;
      body: string;
    }
  | {
      kind: 'ci';
      status: 'failure' | 'success';
      sha: string;
      statsLabel: string;
      checks: CICheckRow[];
      extraBody: string;
    }
  | {
      kind: 'review';
      verdict: 'approved' | 'changes_requested' | 'commented' | 'dismissed';
      label: string;
      body: string;
    }
  | {
      kind: 'inline_comment';
      filePath: string;
      lineNumber?: string;
      body: string;
    };

function splitFirstLine(text: string): { firstLine: string; rest: string } {
  const nl = text.indexOf('\n');
  if (nl === -1) return { firstLine: text.trim(), rest: '' };
  return {
    firstLine: text.slice(0, nl).trim(),
    rest: text.slice(nl + 1).trim(),
  };
}

function parseCIChecksFromBody(rest: string): { checks: CICheckRow[]; extraBody: string } {
  if (!rest) return { checks: [], extraBody: '' };
  const lines = rest.split('\n');
  const rawItems: string[] = [];
  const extraLines: string[] = [];

  for (const line of lines) {
    if (/^\s*-\s+\*\*(.+?)\*\*/.test(line)) {
      rawItems.push(line.trim());
    } else if (rawItems.length > 0 && line.trim() !== '' && !/^(?:#{1,6}\s|```|~~~|<details)/i.test(line.trim())) {
      rawItems[rawItems.length - 1] += '\n' + line.trim();
    } else if (line.trim() !== '') {
      extraLines.push(line);
    }
  }

  const checks: CICheckRow[] = [];
  for (const item of rawItems) {
    let working = item;
    let extractedUrl: string | null = null;

    const urlTail = working.match(/\s+\((?:\[[^\]]*\]\()?(https?:\/\/[^\s)]+)\)?\)\s*$/);
    if (urlTail) {
      extractedUrl = sanitizeSafeLinkUrl(urlTail[1]);
      working = working.slice(0, urlTail.index).trim();
    }

    const m = working.match(/^-\s+\*\*(.+?)\*\*(?:\s+\(`?([^)`]+)`?\))?(?:\s*:\s*([\s\S]+))?$/);
    if (m) {
      checks.push({
        name: decodeHtmlEntities(m[1].trim()),
        conclusion: decodeHtmlEntities((m[2] || 'failure').trim()),
        detail: m[3] ? m[3].trim() : undefined,
        url: extractedUrl,
      });
    } else {
      extraLines.push(item);
    }
  }

  return {
    checks,
    extraBody: extraLines.join('\n').trim(),
  };
}

function detectGitHubEventEnvelope(text: string, messageSource?: string): GitHubEventEnvelope | null {
  if (!text) return null;
  const { firstLine, rest } = splitFirstLine(text);

  // 1. PR opened header: [PR #7378 · feat/x → main] Add feature
  const prMatch = firstLine.match(/^\[PR\s+#(\d+)\s*·\s*(.+?)\s*(?:→|->|&rarr;)\s*(.+?)\]\s+(.+)$/i);
  if (prMatch) {
    return {
      kind: 'pr',
      number: prMatch[1],
      headBranch: decodeHtmlEntities(prMatch[2].trim()),
      baseBranch: decodeHtmlEntities(prMatch[3].trim()),
      title: decodeHtmlEntities(prMatch[4].trim()),
      body: rest,
    };
  }

  // 2. Issue opened header: [Issue #123] Fix bug
  const issueMatch = firstLine.match(/^\[Issue\s+#(\d+)\]\s+(.+)$/i);
  if (issueMatch) {
    return {
      kind: 'issue',
      number: issueMatch[1],
      title: decodeHtmlEntities(issueMatch[2].trim()),
      body: rest,
    };
  }

  // 3. Branch push header: [Branch feat/x · a1b2c3d] Commit message
  const branchMatch = firstLine.match(/^\[Branch\s+(.+?)\s*·\s*([0-9a-fA-F]{4,40}|HEAD)\]\s+(.+)$/i);
  if (branchMatch) {
    return {
      kind: 'branch',
      branch: decodeHtmlEntities(branchMatch[1].trim()),
      sha: branchMatch[2].trim(),
      title: decodeHtmlEntities(branchMatch[3].trim()),
      body: rest,
    };
  }

  // 4. CI status summary: ❌ CI failed on commit a1b2c3d (...) / ✅ CI passed on commit a1b2c3d (...)
  const ciMatch = firstLine.match(
    /^(?:(❌|✅)\s*)?CI\s+(failed|passed)\s+on\s+commit\s+`?([0-9a-fA-F]{4,40}|head)`?(?:\s+\(([^)]+)\))?\s*$/i,
  );
  if (ciMatch) {
    const status = ciMatch[2].toLowerCase() === 'failed' ? 'failure' : 'success';
    const { checks, extraBody } = parseCIChecksFromBody(rest);
    return {
      kind: 'ci',
      status,
      sha: ciMatch[3],
      statsLabel: ciMatch[4] ? decodeHtmlEntities(ciMatch[4].trim()) : '',
      checks,
      extraBody,
    };
  }

  // 5. Top-level PR Review verdict header
  const isReviewSrc = Boolean(messageSource && messageSource.startsWith('gh_review_') && messageSource !== 'gh_review_comment');
  if (/^✅\s*Approved(?:\s+PR)?\s*$/i.test(firstLine) || (isReviewSrc && /^Approved(?:\s+PR)?\s*$/i.test(firstLine))) {
    return { kind: 'review', verdict: 'approved', label: 'Approved', body: rest };
  }
  if (
    /^⚠️\s*Changes\s+requested\s*$/i.test(firstLine) ||
    (isReviewSrc && /^Changes\s+requested\s*$/i.test(firstLine))
  ) {
    return { kind: 'review', verdict: 'changes_requested', label: 'Changes requested', body: rest };
  }
  if (/^💬\s*Reviewed\s+PR\s*$/i.test(firstLine)) {
    return { kind: 'review', verdict: 'commented', label: 'Reviewed', body: rest };
  }
  if (/^💬\s*Review\s+dismissed\s*$/i.test(firstLine)) {
    return { kind: 'review', verdict: 'dismissed', label: 'Review dismissed', body: rest };
  }

  // 6. Inline code review comment: 📄 `path/to/file.ts:42`
  const fileMatch = firstLine.match(/^📄\s*`([^`]+)`\s*$/);
  if (fileMatch) {
    const rawPath = fileMatch[1].trim();
    const colonMatch = rawPath.match(/^(.+):(\d+)$/);
    if (colonMatch) {
      return {
        kind: 'inline_comment',
        filePath: colonMatch[1],
        lineNumber: colonMatch[2],
        body: rest,
      };
    }
    return {
      kind: 'inline_comment',
      filePath: rawPath,
      body: rest,
    };
  }

  return null;
}

// ---------------------------------------------------------------------------
// Tag-Depth Scanner for Recursive <details><summary>...</summary>...</details>
// ---------------------------------------------------------------------------

type DetailsSegment =
  | { type: 'markdown'; content: string }
  | { type: 'details'; defaultOpen: boolean; summaryRaw: string; bodyRaw: string };

function findMatchingFenceEnd(text: string, fenceStart: number, fenceChar: string, fenceLen: number): number {
  const nlAfterOpen = text.indexOf('\n', fenceStart);
  if (nlAfterOpen === -1) return text.length;
  let pos = nlAfterOpen + 1;
  const closeRe = new RegExp(`^\\s{0,3}${fenceChar}{${fenceLen},}\\s*$`);
  while (pos < text.length) {
    const nextNl = text.indexOf('\n', pos);
    const lineEnd = nextNl === -1 ? text.length : nextNl;
    const line = text.slice(pos, lineEnd);
    if (closeRe.test(line)) {
      return nextNl === -1 ? text.length : nextNl + 1;
    }
    pos = nextNl === -1 ? text.length : nextNl + 1;
  }
  return text.length;
}

function extractLeadingSummary(innerHtml: string): { summaryRaw: string; bodyRaw: string } {
  // Look for <summary ...>...</summary> near the start before any nested <details>
  const trimmedLeading = innerHtml.replace(/^\s+/, '');
  const openMatch = trimmedLeading.match(/^<summary\b[^>]*>/i);
  if (!openMatch) {
    return { summaryRaw: 'Detalhes', bodyRaw: innerHtml.trim() };
  }
  const afterOpen = trimmedLeading.slice(openMatch[0].length);
  const closeMatch = afterOpen.match(/<\/summary\s*>/i);
  if (!closeMatch || closeMatch.index === undefined) {
    return { summaryRaw: 'Detalhes', bodyRaw: innerHtml.trim() };
  }
  const summaryRaw = afterOpen.slice(0, closeMatch.index).trim() || 'Detalhes';
  const bodyRaw = afterOpen.slice(closeMatch.index + closeMatch[0].length).trim();
  return { summaryRaw, bodyRaw };
}

function splitTopLevelDetailsBlocks(text: string): DetailsSegment[] {
  if (!/<details\b/i.test(text)) {
    return [{ type: 'markdown', content: text }];
  }

  const segments: DetailsSegment[] = [];
  let lastEmitPos = 0;
  let pos = 0;
  let depth = 0;
  let outerInnerStart = 0;
  let outerDefaultOpen = false;

  while (pos < text.length) {
    // 1. At start of a line, skip over fenced code blocks so <details> inside code fences is ignored.
    const isLineStart = pos === 0 || text[pos - 1] === '\n';
    if (isLineStart) {
      const lineEnd = text.indexOf('\n', pos);
      const lineSlice = text.slice(pos, lineEnd === -1 ? text.length : lineEnd);
      const fenceMatch = lineSlice.match(/^\s{0,3}(`{3,}|~{3,})/);
      if (fenceMatch) {
        pos = findMatchingFenceEnd(text, pos, fenceMatch[1][0], fenceMatch[1].length);
        continue;
      }
    }

    // 2. Skip inline backtick code spans
    if (text[pos] === '`') {
      let tickLen = 1;
      while (pos + tickLen < text.length && text[pos + tickLen] === '`') {
        tickLen++;
      }
      const ticks = '`'.repeat(tickLen);
      const closeIdx = text.indexOf(ticks, pos + tickLen);
      if (closeIdx !== -1) {
        pos = closeIdx + tickLen;
        continue;
      }
      pos += tickLen;
      continue;
    }

    // 3. Inspect <details ...> or </details>
    if (text[pos] === '<') {
      const rest = text.slice(pos);
      const openMatch = rest.match(/^<details\b([^>]*)>/i);
      if (openMatch && !openMatch[0].endsWith('/>')) {
        if (depth === 0) {
          const before = text.slice(lastEmitPos, pos);
          if (before.trim()) {
            segments.push({ type: 'markdown', content: before });
          }
          outerDefaultOpen = /\bopen\b/i.test(openMatch[1] || '');
          outerInnerStart = pos + openMatch[0].length;
        }
        depth++;
        pos += openMatch[0].length;
        continue;
      }

      const closeMatch = rest.match(/^<\/details\s*>/i);
      if (closeMatch && depth > 0) {
        depth--;
        if (depth === 0) {
          const inner = text.slice(outerInnerStart, pos);
          const { summaryRaw, bodyRaw } = extractLeadingSummary(inner);
          segments.push({
            type: 'details',
            defaultOpen: outerDefaultOpen,
            summaryRaw,
            bodyRaw,
          });
          lastEmitPos = pos + closeMatch[0].length;
        }
        pos += closeMatch[0].length;
        continue;
      }
    }

    pos++;
  }

  // Handle unclosed trailing <details> gracefully if truncated
  if (depth > 0) {
    const inner = text.slice(outerInnerStart);
    const { summaryRaw, bodyRaw } = extractLeadingSummary(inner);
    segments.push({
      type: 'details',
      defaultOpen: outerDefaultOpen,
      summaryRaw,
      bodyRaw,
    });
  } else if (lastEmitPos < text.length) {
    const tail = text.slice(lastEmitPos);
    if (tail.trim()) {
      segments.push({ type: 'markdown', content: tail });
    }
  }

  return segments;
}

// ---------------------------------------------------------------------------
// Block-Level GFM + Safe HTML AST & Parser
// ---------------------------------------------------------------------------

type AlertKind = 'NOTE' | 'TIP' | 'IMPORTANT' | 'WARNING' | 'CAUTION';
type TableAlign = 'left' | 'center' | 'right' | null;

interface ListItemNode {
  checked: boolean | null;
  inlineText: string;
  children: MarkdownBlock[];
}

type MarkdownBlock =
  | { type: 'heading'; level: 1 | 2 | 3 | 4 | 5 | 6; text: string }
  | { type: 'code'; lang: string; code: string }
  | { type: 'hr' }
  | { type: 'table'; headers: string[]; alignments: TableAlign[]; rows: string[][] }
  | { type: 'blockquote'; alertKind?: AlertKind; children: MarkdownBlock[] }
  | { type: 'list'; ordered: boolean; start: number; items: ListItemNode[] }
  | { type: 'paragraph'; text: string };

function isHorizontalRuleLine(line: string): boolean {
  const t = line.trim();
  if (/^<hr\b[^>]*\/?>$/i.test(t)) return true;
  if (t.length < 3) return false;
  return /^(?:-\s*){3,}$/.test(t) || /^(?:\*\s*){3,}$/.test(t) || /^(?:_\s*){3,}$/.test(t);
}

function splitTableRowCells(line: string): string[] {
  let trimmed = line.trim();
  if (trimmed.startsWith('|')) trimmed = trimmed.slice(1);
  if (trimmed.endsWith('|') && !trimmed.endsWith('\\|')) {
    trimmed = trimmed.slice(0, -1);
  }

  const cells: string[] = [];
  let cur = '';
  let i = 0;
  let inBackticks = 0;

  while (i < trimmed.length) {
    const ch = trimmed[i];
    if (ch === '\\' && inBackticks === 0 && i + 1 < trimmed.length && trimmed[i + 1] === '|') {
      cur += '|';
      i += 2;
      continue;
    }
    if (ch === '`') {
      let run = 1;
      while (i + run < trimmed.length && trimmed[i + run] === '`') run++;
      if (inBackticks === 0) {
        inBackticks = run;
      } else if (inBackticks === run) {
        inBackticks = 0;
      }
      cur += '`'.repeat(run);
      i += run;
      continue;
    }
    if (ch === '|' && inBackticks === 0) {
      cells.push(cur.trim());
      cur = '';
      i++;
      continue;
    }
    cur += ch;
    i++;
  }
  cells.push(cur.trim());
  return cells;
}

function parseTableDelimiterAlignments(line: string): TableAlign[] | null {
  if (!line.includes('|')) return null;
  const cells = splitTableRowCells(line);
  if (cells.length === 0) return null;
  const out: TableAlign[] = [];
  for (const c of cells) {
    if (!/^:?-+:?$/.test(c)) return null;
    const left = c.startsWith(':');
    const right = c.endsWith(':');
    if (left && right) out.push('center');
    else if (right) out.push('right');
    else if (left) out.push('left');
    else out.push(null);
  }
  return out;
}

function matchListLine(line: string): {
  indent: number;
  ordered: boolean;
  orderNum: number;
  content: string;
} | null {
  if (isHorizontalRuleLine(line)) return null;
  const expanded = line.replace(/^\t+/, (tabs) => '  '.repeat(tabs.length));
  const ul = expanded.match(/^(\s*)([-*+])\s+(.*)$/);
  if (ul) {
    return {
      indent: ul[1].length,
      ordered: false,
      orderNum: 1,
      content: ul[3],
    };
  }
  const ol = expanded.match(/^(\s*)(\d{1,9})[.)]\s+(.*)$/);
  if (ol) {
    return {
      indent: ol[1].length,
      ordered: true,
      orderNum: Number.parseInt(ol[2], 10) || 1,
      content: ol[3],
    };
  }
  return null;
}

function stripBlockWrapperHtmlLines(line: string): string {
  // Remove standalone benign HTML layout wrappers bots emit around badges/sections
  return line
    .replace(/^\s*<\/?(?:div|section|center|p)\b[^>]*>\s*$/gi, '')
    .replace(/^\s*<(?:div|p|center)\b[^>]*>([\s\S]*?)<\/(?:div|p|center)\s*>\s*$/i, '$1');
}

function parseListBlock(
  lines: string[],
  startIdx: number,
  depth: number,
): { block: MarkdownBlock; nextIdx: number } {
  const first = matchListLine(lines[startIdx])!;
  const baseIndent = first.indent;
  const ordered = first.ordered;
  const startNum = first.orderNum;
  const items: ListItemNode[] = [];

  let i = startIdx;

  while (i < lines.length) {
    const rawLine = lines[i];
    if (rawLine.trim() === '') {
      // Peek ahead past blank lines
      let peek = i + 1;
      while (peek < lines.length && lines[peek].trim() === '') peek++;
      if (peek >= lines.length) {
        i = peek;
        break;
      }
      const nextList = matchListLine(lines[peek]);
      if (nextList && nextList.indent >= baseIndent) {
        i = peek;
        continue;
      }
      const nextIndent = lines[peek].replace(/^\t+/, (t) => '  '.repeat(t.length)).match(/^(\s*)/)?.[1].length ?? 0;
      if (items.length > 0 && nextIndent >= baseIndent + 2) {
        i = peek;
        continue;
      }
      break;
    }

    const lm = matchListLine(rawLine);
    if (!lm) break;
    if (lm.indent < baseIndent) break;

    // If indented deeper than current list level without an owning item, clamp to current level;
    // otherwise attach as nested sub-list of the previous item!
    if (lm.indent >= baseIndent + 2 && items.length > 0 && depth < MAX_BLOCK_DEPTH) {
      const sub = parseListBlock(lines, i, depth + 1);
      items[items.length - 1].children.push(sub.block);
      i = sub.nextIdx;
      continue;
    }

    // If list type switches at exact same indent (unordered <-> ordered), end this list
    if (lm.indent < baseIndent + 2 && lm.ordered !== ordered && items.length > 0) {
      break;
    }

    let checked: boolean | null = null;
    let firstText = lm.content;
    const taskMatch = firstText.match(/^\[([ xX])\](?:\s+(.*)|$)/);
    if (taskMatch) {
      checked = taskMatch[1].toLowerCase() === 'x';
      firstText = taskMatch[2] ?? '';
    }

    const inlineLines: string[] = [firstText];
    const childLines: string[] = [];
    i++;

    // Gather continuation lines or nested blocks belonging to this list item
    while (i < lines.length) {
      const cont = lines[i];
      if (cont.trim() === '') {
        let peek = i + 1;
        while (peek < lines.length && lines[peek].trim() === '') peek++;
        if (peek >= lines.length) break;
        const peekLm = matchListLine(lines[peek]);
        if (peekLm && peekLm.indent <= baseIndent + 1) {
          break;
        }
        const peekExpanded = lines[peek].replace(/^\t+/, (t) => '  '.repeat(t.length));
        const peekIndent = peekExpanded.match(/^(\s*)/)?.[1].length ?? 0;
        if (peekIndent >= baseIndent + 2) {
          if (childLines.length > 0) childLines.push('');
          i = peek;
          continue;
        }
        break;
      }

      if (isHorizontalRuleLine(cont) || /^\s{0,3}#{1,6}\s+/.test(cont)) {
        break;
      }

      const nextLm = matchListLine(cont);
      if (nextLm) {
        if (nextLm.indent >= baseIndent + 2 && depth < MAX_BLOCK_DEPTH) {
          if (childLines.length > 0) {
            // Flush accumulated child blocks before nested list
          }
          break;
        }
        break;
      }

      const expanded = cont.replace(/^\t+/, (t) => '  '.repeat(t.length));
      const indent = expanded.match(/^(\s*)/)?.[1].length ?? 0;

      // Indented fenced code block inside list item
      const fence = expanded.match(/^\s*(`{3,}|~{3,})/);
      if (fence && indent >= baseIndent + 2) {
        const stripAmt = Math.min(indent, baseIndent + 2);
        const fenceChar = fence[1][0];
        const fenceLen = fence[1].length;
        const closeRe = new RegExp(`^\\s*${fenceChar}{${fenceLen},}\\s*$`);
        childLines.push(expanded.slice(stripAmt));
        i++;
        while (i < lines.length) {
          const fl = lines[i].replace(/^\t+/, (t) => '  '.repeat(t.length));
          childLines.push(fl.slice(Math.min(fl.match(/^(\s*)/)?.[1].length ?? 0, stripAmt)));
          i++;
          if (closeRe.test(fl)) break;
        }
        continue;
      }

      if (indent >= baseIndent + 2) {
        const stripped = expanded.slice(baseIndent + 2);
        if (childLines.length > 0) {
          childLines.push(stripped);
        } else {
          inlineLines.push(stripped);
        }
        i++;
        continue;
      }

      // Lazy continuation line inside tight list item (unless starting blockquote/fence/table)
      if (/^\s{0,3}(?:>|`{3,}|~{3,})/.test(cont)) {
        break;
      }
      inlineLines.push(cont.trim());
      i++;
    }

    const parsedChildren =
      childLines.length > 0 && depth < MAX_BLOCK_DEPTH
        ? parseMarkdownBlocks(childLines.join('\n'), depth + 1)
        : [];

    items.push({
      checked,
      inlineText: inlineLines.join('\n').trim(),
      children: parsedChildren,
    });
  }

  return {
    block: {
      type: 'list',
      ordered,
      start: startNum,
      items,
    },
    nextIdx: Math.max(i, startIdx + 1),
  };
}

function normalizePreBlocks(raw: string): string {
  // Convert HTML <pre><code>...</code></pre> blocks into fenced code blocks with decoded entities
  if (!/<pre\b/i.test(raw)) return raw;
  return raw.replace(
    /<pre\b([^>]*)>\s*(?:<code\b([^>]*)>)?([\s\S]*?)(?:<\/code\s*>)?\s*<\/pre\s*>/gi,
    (_full, preAttrs: string, codeAttrs: string, inner: string) => {
      const attrs = `${preAttrs || ''} ${codeAttrs || ''}`;
      const langMatch = attrs.match(/(?:language-|lang=["']?)([a-zA-Z0-9_+-]+)/i);
      const lang = langMatch ? langMatch[1] : '';
      const cleanCode = decodeHtmlEntities(inner.replace(/<br\s*\/?>/gi, '\n')).replace(/^\n+|\n+$/g, '');
      const fence = cleanCode.includes('```') ? '````' : '```';
      return `\n${fence}${lang}\n${cleanCode}\n${fence}\n`;
    },
  );
}

function normalizeHtmlBlockquotes(raw: string): string {
  if (!/<blockquote\b/i.test(raw)) return raw;
  return raw.replace(/<blockquote\b[^>]*>([\s\S]*?)<\/blockquote\s*>/gi, (_full, inner: string) => {
    const quoted = inner
      .trim()
      .split('\n')
      .map((l) => `> ${l}`)
      .join('\n');
    return `\n${quoted}\n`;
  });
}

function parseMarkdownBlocks(rawText: string, depth = 0): MarkdownBlock[] {
  if (!rawText || !rawText.trim()) return [];
  if (depth > MAX_BLOCK_DEPTH) {
    return [{ type: 'paragraph', text: rawText.trim() }];
  }

  const prepared = normalizeHtmlBlockquotes(normalizePreBlocks(rawText));
  const lines = prepared.split('\n');
  const blocks: MarkdownBlock[] = [];
  let i = 0;

  while (i < lines.length) {
    const rawLine = lines[i];
    const cleanedSingle = stripBlockWrapperHtmlLines(rawLine);

    if (cleanedSingle.trim() === '') {
      i++;
      continue;
    }

    // 1. Fenced code block (```lang or ~~~lang)
    const fenceMatch = rawLine.match(/^\s{0,3}(`{3,}|~{3,})\s*([^\s`~]*).*$/);
    if (fenceMatch) {
      const fenceChar = fenceMatch[1][0];
      const fenceLen = fenceMatch[1].length;
      const lang = (fenceMatch[2] || '').trim().toLowerCase();
      const closeRe = new RegExp(`^\\s{0,3}${fenceChar}{${fenceLen},}\\s*$`);
      const codeLines: string[] = [];
      i++;
      while (i < lines.length) {
        if (closeRe.test(lines[i])) {
          i++;
          break;
        }
        codeLines.push(lines[i]);
        i++;
      }
      blocks.push({ type: 'code', lang, code: codeLines.join('\n') });
      continue;
    }

    // 2. HTML Heading <h1>..<h6> on single line
    const htmlHeading = cleanedSingle.match(/^\s*<h([1-6])\b[^>]*>([\s\S]*?)<\/h\1\s*>\s*$/i);
    if (htmlHeading) {
      const level = Number.parseInt(htmlHeading[1], 10) as 1 | 2 | 3 | 4 | 5 | 6;
      blocks.push({ type: 'heading', level, text: htmlHeading[2].trim() });
      i++;
      continue;
    }

    // 3. ATX Heading (# .. ######)
    const headingMatch = cleanedSingle.match(/^\s{0,3}(#{1,6})\s+(.+?)\s*#*\s*$/);
    if (headingMatch) {
      const level = headingMatch[1].length as 1 | 2 | 3 | 4 | 5 | 6;
      blocks.push({ type: 'heading', level, text: headingMatch[2].trim() });
      i++;
      continue;
    }

    // 4. Horizontal Rule (---, ***, ___, <hr/>)
    if (isHorizontalRuleLine(cleanedSingle)) {
      blocks.push({ type: 'hr' });
      i++;
      continue;
    }

    // 5. Blockquote & GitHub Alerts (> [!NOTE], > [!TIP], > [!IMPORTANT], > [!WARNING], > [!CAUTION])
    if (/^\s{0,3}>/.test(cleanedSingle)) {
      const quoteLines: string[] = [];
      while (i < lines.length) {
        const ql = lines[i];
        const qm = ql.match(/^\s{0,3}>\s?(.*)$/);
        if (qm) {
          quoteLines.push(qm[1]);
          i++;
          continue;
        }
        break;
      }

      let alertKind: AlertKind | undefined;
      if (quoteLines.length > 0) {
        const alertMatch = quoteLines[0].match(/^\s*\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]\s*(.*)$/i);
        if (alertMatch) {
          alertKind = alertMatch[1].toUpperCase() as AlertKind;
          const restFirst = alertMatch[2].trim();
          if (restFirst) {
            quoteLines[0] = restFirst;
          } else {
            quoteLines.shift();
          }
        }
      }

      const children = parseMarkdownBlocks(quoteLines.join('\n'), depth + 1);
      blocks.push({ type: 'blockquote', alertKind, children });
      continue;
    }

    // 6. GFM Table (Header row + |---|---| delimiter row + body rows)
    if (cleanedSingle.includes('|') && i + 1 < lines.length) {
      const alignments = parseTableDelimiterAlignments(lines[i + 1]);
      if (alignments) {
        const headers = splitTableRowCells(cleanedSingle);
        if (headers.length > 0 && headers.some((h) => h.length > 0)) {
          const colCount = headers.length;
          const normAligns: TableAlign[] = Array.from({ length: colCount }, (_, idx) => alignments[idx] ?? null);
          const rows: string[][] = [];
          i += 2;
          while (i < lines.length) {
            const rl = lines[i];
            if (rl.trim() === '' || !rl.includes('|')) break;
            if (/^\s{0,3}(?:`{3,}|~{3,}|#{1,6}\s|>)/.test(rl)) break;
            const rawCells = splitTableRowCells(rl);
            const normalizedRow = Array.from({ length: colCount }, (_, idx) => rawCells[idx] ?? '');
            rows.push(normalizedRow);
            i++;
          }
          blocks.push({
            type: 'table',
            headers,
            alignments: normAligns,
            rows,
          });
          continue;
        }
      }
    }

    // 7. Unordered / Ordered / Task Lists
    if (matchListLine(cleanedSingle)) {
      const { block, nextIdx } = parseListBlock(lines, i, depth);
      blocks.push(block);
      i = nextIdx;
      continue;
    }

    // 8. Setext Heading (Title followed by === or ---)
    if (
      i + 1 < lines.length &&
      /^\s{0,3}(?:={3,}|-{3,})\s*$/.test(lines[i + 1]) &&
      !cleanedSingle.includes('|')
    ) {
      const isH1 = lines[i + 1].trim().startsWith('=');
      blocks.push({
        type: 'heading',
        level: isH1 ? 1 : 2,
        text: cleanedSingle.trim(),
      });
      i += 2;
      continue;
    }

    // 9. Paragraph (accumulate consecutive plain lines until next structural block)
    const paraLines: string[] = [cleanedSingle];
    i++;
    while (i < lines.length) {
      const nextRaw = lines[i];
      const nextClean = stripBlockWrapperHtmlLines(nextRaw);
      if (nextClean.trim() === '') break;
      if (/^\s{0,3}(?:`{3,}|~{3,})/.test(nextRaw)) break;
      if (/^\s{0,3}#{1,6}\s+/.test(nextClean)) break;
      if (/^\s*<h[1-6]\b/i.test(nextClean)) break;
      if (isHorizontalRuleLine(nextClean)) break;
      if (/^\s{0,3}>/.test(nextClean)) break;
      if (matchListLine(nextClean)) break;
      if (nextClean.includes('|') && i + 1 < lines.length && parseTableDelimiterAlignments(lines[i + 1])) {
        break;
      }
      paraLines.push(nextClean);
      i++;
    }

    const joined = paraLines.join('\n').trim();
    if (joined) {
      blocks.push({ type: 'paragraph', text: joined });
    }
  }

  return blocks;
}

// ---------------------------------------------------------------------------
// Inline GFM & Safe Inline HTML Parser -> Pure React Elements
// ---------------------------------------------------------------------------

function extractHtmlAttr(attrs: string, name: string): string | undefined {
  const re = new RegExp(`\\b${name}\\s*=\\s*(?:"([^"]*)"|'([^']*)'|([^\\s"'>]+))`, 'i');
  const m = attrs.match(re);
  if (!m) return undefined;
  return m[1] ?? m[2] ?? m[3];
}

function findBalancedBrackets(text: string, openPos: number): number {
  // openPos points to '['; returns matching ']' index or -1
  let depth = 0;
  let i = openPos;
  while (i < text.length) {
    const ch = text[i];
    if (ch === '\\' && i + 1 < text.length) {
      i += 2;
      continue;
    }
    if (ch === '`') {
      let run = 1;
      while (i + run < text.length && text[i + run] === '`') run++;
      const closeIdx = text.indexOf('`'.repeat(run), i + run);
      if (closeIdx !== -1) {
        i = closeIdx + run;
        continue;
      }
    }
    if (ch === '[') depth++;
    else if (ch === ']') {
      depth--;
      if (depth === 0) return i;
    }
    i++;
  }
  return -1;
}

function parseLinkDestination(text: string, parenOpenPos: number): { url: string; title?: string; endPos: number } | null {
  // parenOpenPos points to '(' right after ']'
  if (parenOpenPos >= text.length || text[parenOpenPos] !== '(') return null;
  let i = parenOpenPos + 1;
  while (i < text.length && (text[i] === ' ' || text[i] === '\t')) i++;

  let url = '';
  if (text[i] === '<') {
    const gt = text.indexOf('>', i + 1);
    if (gt === -1) return null;
    url = text.slice(i + 1, gt);
    i = gt + 1;
  } else {
    let parenDepth = 0;
    const urlStart = i;
    while (i < text.length) {
      const ch = text[i];
      if (ch === ' ' || ch === '\t' || ch === '\n') break;
      if (ch === '(') {
        parenDepth++;
      } else if (ch === ')') {
        if (parenDepth === 0) break;
        parenDepth--;
      }
      i++;
    }
    url = text.slice(urlStart, i);
  }

  while (i < text.length && (text[i] === ' ' || text[i] === '\t')) i++;

  let title: string | undefined;
  if (i < text.length && (text[i] === '"' || text[i] === "'")) {
    const quote = text[i];
    const closeQuote = text.indexOf(quote, i + 1);
    if (closeQuote === -1) return null;
    title = text.slice(i + 1, closeQuote);
    i = closeQuote + 1;
    while (i < text.length && (text[i] === ' ' || text[i] === '\t')) i++;
  }

  if (i >= text.length || text[i] !== ')') return null;
  return { url, title, endPos: i + 1 };
}

const INLINE_PAIRED_TAGS = new Set([
  'code',
  'strong',
  'b',
  'em',
  'i',
  'del',
  's',
  'sub',
  'sup',
  'kbd',
  'a',
  'span',
  'ins',
  'u',
  'h1',
  'h2',
  'h3',
  'h4',
  'h5',
  'h6',
]);

function matchPairedInlineHtmlTag(
  text: string,
  pos: number,
): { tag: string; attrs: string; inner: string; endPos: number } | null {
  const slice = text.slice(pos);
  const openMatch = slice.match(/^<([a-zA-Z][a-zA-Z0-9]*)\b([^>]*)>/);
  if (!openMatch || openMatch[0].endsWith('/>')) return null;
  const tag = openMatch[1].toLowerCase();
  if (!INLINE_PAIRED_TAGS.has(tag)) return null;

  const attrs = openMatch[2] || '';
  const innerStart = pos + openMatch[0].length;
  let scan = innerStart;
  let depth = 1;
  const openRe = new RegExp(`^<${tag}\\b[^>]*>`, 'i');
  const closeRe = new RegExp(`^<\\/${tag}\\s*>`, 'i');

  while (scan < text.length) {
    if (text[scan] === '<') {
      const rem = text.slice(scan);
      const cm = rem.match(closeRe);
      if (cm) {
        depth--;
        if (depth === 0) {
          return {
            tag,
            attrs,
            inner: text.slice(innerStart, scan),
            endPos: scan + cm[0].length,
          };
        }
        scan += cm[0].length;
        continue;
      }
      const om = rem.match(openRe);
      if (om && !om[0].endsWith('/>')) {
        depth++;
        scan += om[0].length;
        continue;
      }
    }
    scan++;
  }
  return null;
}

function trimBareAutolink(rawUrl: string): { cleanUrl: string; trailing: string } {
  let end = rawUrl.length;
  while (end > 0) {
    const ch = rawUrl[end - 1];
    if (/[.,;:!?'"`]/.test(ch)) {
      end--;
      continue;
    }
    if (ch === ')') {
      const candidate = rawUrl.slice(0, end);
      const opens = (candidate.match(/\(/g) || []).length;
      const closes = (candidate.match(/\)/g) || []).length;
      if (closes > opens) {
        end--;
        continue;
      }
    }
    if (ch === ']') {
      const candidate = rawUrl.slice(0, end);
      const opens = (candidate.match(/\[/g) || []).length;
      const closes = (candidate.match(/\]/g) || []).length;
      if (closes > opens) {
        end--;
        continue;
      }
    }
    break;
  }
  return {
    cleanUrl: rawUrl.slice(0, end),
    trailing: rawUrl.slice(end),
  };
}

function isWordChar(ch: string | undefined): boolean {
  if (!ch) return false;
  return /[A-Za-z0-9_]/.test(ch);
}

function renderPlainTextWithAutolinksAndMentions(raw: string, keyPrefix: string): ReactNode[] {
  if (!raw) return [];
  // Tokenize newlines, bare https?:// URLs, and @mentions
  const out: ReactNode[] = [];
  const lines = raw.split('\n');

  lines.forEach((line, lineIdx) => {
    if (lineIdx > 0) {
      out.push(<br key={`${keyPrefix}-nl-${lineIdx}`} />);
    }
    if (!line) return;

    const tokenRe = /(https?:\/\/[^\s<]+)|((?:^|[^A-Za-z0-9_])@[A-Za-z0-9][A-Za-z0-9-]{0,38}(?:\/[A-Za-z0-9._-]+)?(?:\[bot\])?)/g;
    let last = 0;
    let m: RegExpExecArray | null;
    let tokIdx = 0;

    while ((m = tokenRe.exec(line)) !== null) {
      if (m[1]) {
        if (m.index > last) {
          out.push(decodeHtmlEntities(line.slice(last, m.index)));
        }
        const { cleanUrl, trailing } = trimBareAutolink(m[1]);
        const safe = sanitizeSafeLinkUrl(cleanUrl);
        if (safe) {
          out.push(
            <a
              key={`${keyPrefix}-${lineIdx}-url-${tokIdx++}`}
              href={safe}
              target="_blank"
              rel="noopener noreferrer"
              onClick={(e) => e.stopPropagation()}
              className="text-status-info underline decoration-status-info/40 underline-offset-2 transition-colors hover:decoration-status-info break-all"
            >
              {decodeHtmlEntities(cleanUrl)}
            </a>,
          );
        } else {
          out.push(decodeHtmlEntities(cleanUrl));
        }
        if (trailing) {
          out.push(decodeHtmlEntities(trailing));
        }
        last = m.index + m[1].length;
      } else if (m[2]) {
        const fullMatch = m[2];
        const atPos = fullMatch.indexOf('@');
        const leadChar = fullMatch.slice(0, atPos);
        const mention = fullMatch.slice(atPos);
        if (m.index + leadChar.length > last) {
          out.push(decodeHtmlEntities(line.slice(last, m.index + leadChar.length)));
        }
        out.push(
          <span
            key={`${keyPrefix}-${lineIdx}-at-${tokIdx++}`}
            className="rounded bg-accent-soft px-1 py-0.5 font-medium text-accent"
          >
            {mention}
          </span>,
        );
        last = m.index + fullMatch.length;
      }
    }

    if (last < line.length) {
      out.push(decodeHtmlEntities(line.slice(last)));
    }
  });

  return out;
}

function renderSafeImageElement(
  rawSrc: string | undefined,
  alt: string | undefined,
  title: string | undefined,
  widthAttr: string | undefined,
  key: string,
): ReactNode {
  const safeSrc = sanitizeSafeImageUrl(rawSrc);
  if (!safeSrc) {
    return alt ? <span key={key} className="text-ink-muted">[image: {decodeHtmlEntities(alt)}]</span> : null;
  }
  const cleanAlt = decodeHtmlEntities(alt || '');
  const cleanTitle = title ? decodeHtmlEntities(title) : undefined;
  const numWidth = widthAttr && /^\d{1,4}$/.test(widthAttr.trim()) ? Number.parseInt(widthAttr.trim(), 10) : undefined;
  const isBadge =
    (numWidth !== undefined && numWidth <= 220) ||
    /shields\.io|badge|sonarcloud|codecov|vercel\.com|img\.shields/i.test(safeSrc);

  return (
    <img
      key={key}
      src={safeSrc}
      alt={cleanAlt}
      title={cleanTitle}
      loading="lazy"
      style={numWidth ? { maxWidth: `min(100%, ${numWidth}px)` } : undefined}
      className={
        isBadge
          ? 'my-0.5 inline-block max-h-8 max-w-full rounded align-middle'
          : 'my-1.5 block max-h-[360px] max-w-full rounded-lg border border-line-subtle bg-surface object-contain'
      }
    />
  );
}

export function renderInlineMarkdown(text: string, keyPrefix = 'in', depth = 0): ReactNode[] {
  if (!text) return [];
  if (depth > MAX_INLINE_DEPTH) {
    return [decodeHtmlEntities(text)];
  }

  const nodes: ReactNode[] = [];
  let plainBuf = '';
  let pos = 0;
  let k = 0;

  const flushPlain = () => {
    if (plainBuf) {
      nodes.push(...renderPlainTextWithAutolinksAndMentions(plainBuf, `${keyPrefix}-p${k++}`));
      plainBuf = '';
    }
  };

  while (pos < text.length) {
    const ch = text[pos];

    // 1. Escaped markdown punctuation (\*, \_, \[, \], \`, \\, etc.)
    if (ch === '\\' && pos + 1 < text.length && /[\\`*_{}[\]()#+\-.!|~<>]/.test(text[pos + 1])) {
      plainBuf += text[pos + 1];
      pos += 2;
      continue;
    }

    // 2. Inline code span (`code` or ``code ` here``)
    if (ch === '`') {
      let tickLen = 1;
      while (pos + tickLen < text.length && text[pos + tickLen] === '`') tickLen++;
      const ticks = '`'.repeat(tickLen);
      const closeIdx = text.indexOf(ticks, pos + tickLen);
      if (closeIdx !== -1) {
        flushPlain();
        let codeContent = text.slice(pos + tickLen, closeIdx);
        if (codeContent.length >= 2 && codeContent.startsWith(' ') && codeContent.endsWith(' ') && codeContent.trim()) {
          codeContent = codeContent.slice(1, -1);
        }
        nodes.push(
          <code
            key={`${keyPrefix}-c${k++}`}
            className="rounded border border-line-subtle bg-surface px-1.5 py-0.5 font-mono text-[12px] text-ink"
          >
            {codeContent}
          </code>,
        );
        pos = closeIdx + tickLen;
        continue;
      }
      plainBuf += ticks;
      pos += tickLen;
      continue;
    }

    // 3. Markdown Image ![alt](url "title")
    if (ch === '!' && pos + 1 < text.length && text[pos + 1] === '[') {
      const closeBracket = findBalancedBrackets(text, pos + 1);
      if (closeBracket !== -1 && closeBracket + 1 < text.length && text[closeBracket + 1] === '(') {
        const dest = parseLinkDestination(text, closeBracket + 1);
        if (dest) {
          flushPlain();
          const alt = text.slice(pos + 2, closeBracket);
          const imgNode = renderSafeImageElement(dest.url, alt, dest.title, undefined, `${keyPrefix}-img${k++}`);
          if (imgNode) nodes.push(imgNode);
          pos = dest.endPos;
          continue;
        }
      }
    }

    // 4. Markdown Link [label](url "title") — supports nested [![badge](img)](url)
    if (ch === '[') {
      const closeBracket = findBalancedBrackets(text, pos);
      if (closeBracket !== -1 && closeBracket + 1 < text.length && text[closeBracket + 1] === '(') {
        const dest = parseLinkDestination(text, closeBracket + 1);
        if (dest) {
          flushPlain();
          const labelRaw = text.slice(pos + 1, closeBracket);
          const safeHref = sanitizeSafeLinkUrl(dest.url);
          const children = renderInlineMarkdown(labelRaw, `${keyPrefix}-lk${k}`, depth + 1);
          if (safeHref) {
            nodes.push(
              <a
                key={`${keyPrefix}-a${k++}`}
                href={safeHref}
                title={dest.title ? decodeHtmlEntities(dest.title) : undefined}
                target="_blank"
                rel="noopener noreferrer"
                onClick={(e) => e.stopPropagation()}
                className="text-status-info underline decoration-status-info/40 underline-offset-2 transition-colors hover:decoration-status-info"
              >
                {children}
              </a>,
            );
          } else {
            nodes.push(<span key={`${keyPrefix}-ul${k++}`}>{children}</span>);
          }
          pos = dest.endPos;
          continue;
        }
      }
    }

    // 5. Angle-bracket autolinks & Safe Inline HTML Tags
    if (ch === '<') {
      const rem = text.slice(pos);

      // 5a. <https://...> or <mailto:...>
      const autoMatch = rem.match(/^<((?:https?:\/\/|mailto:)[^\s>]+)>/i);
      if (autoMatch) {
        const safeHref = sanitizeSafeLinkUrl(autoMatch[1]);
        if (safeHref) {
          flushPlain();
          const display = autoMatch[1].replace(/^mailto:/i, '');
          nodes.push(
            <a
              key={`${keyPrefix}-al${k++}`}
              href={safeHref}
              target="_blank"
              rel="noopener noreferrer"
              onClick={(e) => e.stopPropagation()}
              className="text-status-info underline decoration-status-info/40 underline-offset-2 transition-colors hover:decoration-status-info break-all"
            >
              {decodeHtmlEntities(display)}
            </a>,
          );
          pos += autoMatch[0].length;
          continue;
        }
      }

      // 5b. <br> / <br/>
      const brMatch = rem.match(/^<br\s*\/?>/i);
      if (brMatch) {
        flushPlain();
        nodes.push(<br key={`${keyPrefix}-br${k++}`} />);
        pos += brMatch[0].length;
        continue;
      }

      // 5c. <img ... />
      const imgMatch = rem.match(/^<img\b([^>]*)\/?>/i);
      if (imgMatch) {
        const attrs = imgMatch[1] || '';
        const src = extractHtmlAttr(attrs, 'src');
        const alt = extractHtmlAttr(attrs, 'alt');
        const title = extractHtmlAttr(attrs, 'title');
        const width = extractHtmlAttr(attrs, 'width');
        flushPlain();
        const imgNode = renderSafeImageElement(src, alt, title, width, `${keyPrefix}-himg${k++}`);
        if (imgNode) nodes.push(imgNode);
        pos += imgMatch[0].length;
        continue;
      }

      // 5d. Paired safe inline HTML tags: <code>, <strong>/<b>, <em>/<i>, <del>/<s>, <sub>, <sup>, <kbd>, <a href="...">, <span>
      const paired = matchPairedInlineHtmlTag(text, pos);
      if (paired) {
        flushPlain();
        const childKey = `${keyPrefix}-ht${k++}`;
        switch (paired.tag) {
          case 'code':
            nodes.push(
              <code
                key={childKey}
                className="rounded border border-line-subtle bg-surface px-1.5 py-0.5 font-mono text-[12px] text-ink"
              >
                {decodeHtmlEntities(paired.inner)}
              </code>,
            );
            break;
          case 'strong':
          case 'b':
          case 'h1':
          case 'h2':
          case 'h3':
          case 'h4':
          case 'h5':
          case 'h6':
            nodes.push(
              <strong key={childKey} className="font-semibold text-ink">
                {renderInlineMarkdown(paired.inner, childKey, depth + 1)}
              </strong>,
            );
            break;
          case 'em':
          case 'i':
            nodes.push(
              <em key={childKey} className="italic">
                {renderInlineMarkdown(paired.inner, childKey, depth + 1)}
              </em>,
            );
            break;
          case 'del':
          case 's':
            nodes.push(
              <del key={childKey} className="line-through text-ink-muted">
                {renderInlineMarkdown(paired.inner, childKey, depth + 1)}
              </del>,
            );
            break;
          case 'sub':
            nodes.push(
              <sub key={childKey} className="text-[11.5px] leading-snug text-ink-secondary">
                {renderInlineMarkdown(paired.inner, childKey, depth + 1)}
              </sub>,
            );
            break;
          case 'sup':
            nodes.push(
              <sup key={childKey} className="text-[11px] text-ink-secondary">
                {renderInlineMarkdown(paired.inner, childKey, depth + 1)}
              </sup>,
            );
            break;
          case 'kbd':
            nodes.push(
              <kbd
                key={childKey}
                className="inline-flex items-center rounded border border-line bg-elevated px-1.5 py-0.5 font-mono text-[11px] font-medium text-ink shadow-2xs"
              >
                {renderInlineMarkdown(paired.inner, childKey, depth + 1)}
              </kbd>,
            );
            break;
          case 'a': {
            const href = extractHtmlAttr(paired.attrs, 'href');
            const title = extractHtmlAttr(paired.attrs, 'title');
            const safeHref = sanitizeSafeLinkUrl(href);
            const innerNodes = renderInlineMarkdown(paired.inner, childKey, depth + 1);
            if (safeHref) {
              nodes.push(
                <a
                  key={childKey}
                  href={safeHref}
                  title={title ? decodeHtmlEntities(title) : undefined}
                  target="_blank"
                  rel="noopener noreferrer"
                  onClick={(e) => e.stopPropagation()}
                  className="text-status-info underline decoration-status-info/40 underline-offset-2 transition-colors hover:decoration-status-info"
                >
                  {innerNodes}
                </a>,
              );
            } else {
              nodes.push(<span key={childKey}>{innerNodes}</span>);
            }
            break;
          }
          default:
            nodes.push(
              <span key={childKey}>{renderInlineMarkdown(paired.inner, childKey, depth + 1)}</span>,
            );
            break;
        }
        pos = paired.endPos;
        continue;
      }

      // Strip stray closing/opening benign layout tags (<p>, </p>, <div>, </div>, <span>, </span>, <picture>, <source>)
      const benignLayout = rem.match(/^<\/?(?:p|div|span|center|section|picture|source)\b[^>]*>/i);
      if (benignLayout) {
        pos += benignLayout[0].length;
        continue;
      }
    }

    // 6. Strikethrough ~~text~~
    if (ch === '~' && text[pos + 1] === '~' && text[pos + 2] !== '~') {
      const closeIdx = text.indexOf('~~', pos + 2);
      if (closeIdx > pos + 2) {
        const inner = text.slice(pos + 2, closeIdx);
        if (inner.trim()) {
          flushPlain();
          const childKey = `${keyPrefix}-del${k++}`;
          nodes.push(
            <del key={childKey} className="line-through text-ink-muted">
              {renderInlineMarkdown(inner, childKey, depth + 1)}
            </del>,
          );
          pos = closeIdx + 2;
          continue;
        }
      }
    }

    // 7. Bold **text** or __text__
    if (
      (ch === '*' && text[pos + 1] === '*') ||
      (ch === '_' && text[pos + 1] === '_' && !isWordChar(text[pos - 1]))
    ) {
      const marker = ch + ch;
      let searchFrom = pos + 2;
      let foundClose = -1;
      while (searchFrom < text.length) {
        const candidate = text.indexOf(marker, searchFrom);
        if (candidate === -1) break;
        if (ch === '_' && isWordChar(text[candidate + 2])) {
          searchFrom = candidate + 2;
          continue;
        }
        if (candidate > pos + 2 && text[pos + 2] !== ' ' && text[candidate - 1] !== ' ') {
          foundClose = candidate;
          break;
        }
        // Also allow bold wrapping content when non-empty trimmed
        if (candidate > pos + 2 && text.slice(pos + 2, candidate).trim().length > 0) {
          foundClose = candidate;
          break;
        }
        searchFrom = candidate + 2;
      }
      if (foundClose !== -1) {
        flushPlain();
        const inner = text.slice(pos + 2, foundClose);
        const childKey = `${keyPrefix}-b${k++}`;
        nodes.push(
          <strong key={childKey} className="font-semibold text-ink">
            {renderInlineMarkdown(inner, childKey, depth + 1)}
          </strong>,
        );
        pos = foundClose + 2;
        continue;
      }
    }

    // 8. Italic *text* or _text_ (GFM rule: _italic_ must NOT fire inside snake_case_identifiers)
    if (
      (ch === '*' && text[pos + 1] !== '*' && text[pos + 1] !== ' ') ||
      (ch === '_' && text[pos + 1] !== '_' && text[pos + 1] !== ' ' && !isWordChar(text[pos - 1]))
    ) {
      let searchFrom = pos + 1;
      let foundClose = -1;
      while (searchFrom < text.length) {
        const candidate = text.indexOf(ch, searchFrom);
        if (candidate === -1) break;
        if (text[candidate + 1] === ch) {
          searchFrom = candidate + 2;
          continue;
        }
        if (text[candidate - 1] === ' ' || text[candidate - 1] === '\n') {
          searchFrom = candidate + 1;
          continue;
        }
        if (ch === '_' && isWordChar(text[candidate + 1])) {
          searchFrom = candidate + 1;
          continue;
        }
        const innerSlice = text.slice(pos + 1, candidate);
        if (!innerSlice.includes('\n\n') && innerSlice.trim().length > 0) {
          foundClose = candidate;
          break;
        }
        break;
      }
      if (foundClose !== -1) {
        flushPlain();
        const inner = text.slice(pos + 1, foundClose);
        const childKey = `${keyPrefix}-em${k++}`;
        nodes.push(
          <em key={childKey} className="italic">
            {renderInlineMarkdown(inner, childKey, depth + 1)}
          </em>,
        );
        pos = foundClose + 1;
        continue;
      }
    }

    plainBuf += ch;
    pos++;
  }

  flushPlain();
  return nodes;
}

// ---------------------------------------------------------------------------
// React Block & Accordion Renderers
// ---------------------------------------------------------------------------

function DetailsAccordionCard({
  defaultOpen,
  summaryRaw,
  bodyRaw,
  depth,
}: {
  defaultOpen: boolean;
  summaryRaw: string;
  bodyRaw: string;
  depth: number;
}) {
  const [open, setOpen] = useState(defaultOpen);

  return (
    <div className="my-2 overflow-hidden rounded-lg border border-line-subtle bg-surface/75">
      <div
        role="button"
        tabIndex={0}
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
        onKeyDown={(e) => {
          if (e.key === 'Enter' || e.key === ' ') {
            e.preventDefault();
            setOpen((v) => !v);
          }
        }}
        className={`flex w-full items-center gap-2 px-3 py-2 text-left text-[12.8px] font-medium text-ink transition-colors hover:bg-elevated/60 cursor-pointer select-none ${
          open ? 'border-b border-line-subtle bg-surface' : ''
        }`}
      >
        <ChevronRight
          className={`h-3.5 w-3.5 shrink-0 text-ink-muted transition-transform duration-150 ${
            open ? 'rotate-90 text-ink-secondary' : ''
          }`}
        />
        <div className="min-w-0 flex-1 leading-snug">
          {renderInlineMarkdown(summaryRaw, `sum-${depth}`)}
        </div>
      </div>

      {open && bodyRaw && (
        <div className="px-3.5 py-2.5 text-[13px]">
          <GitHubMarkdownBody text={bodyRaw} depth={depth + 1} />
        </div>
      )}
    </div>
  );
}

function FencedCodeCard({ lang, code }: { lang: string; code: string }) {
  const isDiff = lang === 'diff' || lang === 'patch';
  const isSuggestion = lang === 'suggestion';

  if (isSuggestion) {
    const lines = code.split('\n');
    return (
      <div className="my-2 overflow-hidden rounded-lg border border-status-success/30 bg-surface">
        <div className="flex items-center gap-1.5 border-b border-status-success/20 bg-status-success-soft/50 px-3 py-1.5 text-[11.5px] font-medium text-status-success">
          <Sparkles className="h-3.5 w-3.5 shrink-0" />
          <span>Suggested change</span>
        </div>
        <pre className="overflow-x-auto p-2.5 font-mono text-[12px] leading-[1.55]">
          {lines.map((line, idx) => (
            <div
              key={idx}
              className="flex min-w-full rounded-xs bg-status-success-soft/45 px-2 text-ink"
            >
              <span className="mr-2.5 select-none text-status-success">+</span>
              <span className="whitespace-pre">{line}</span>
            </div>
          ))}
        </pre>
      </div>
    );
  }

  if (isDiff) {
    const lines = code.split('\n');
    return (
      <div className="my-2 overflow-hidden rounded-lg border border-line-subtle bg-surface">
        <pre className="overflow-x-auto py-2 font-mono text-[11.8px] leading-[1.55]">
          {lines.map((line, idx) => {
            const isHunk = line.startsWith('@@');
            const isAdd = line.startsWith('+') && !line.startsWith('+++');
            const isDel = line.startsWith('-') && !line.startsWith('---');
            let rowCls = 'px-3 text-ink-secondary';
            if (isHunk) {
              rowCls = 'bg-status-info-soft/45 px-3 text-status-info';
            } else if (isAdd) {
              rowCls = 'bg-status-success-soft/55 px-3 text-status-success';
            } else if (isDel) {
              rowCls = 'bg-status-danger-soft/55 px-3 text-status-danger';
            }
            return (
              <div key={idx} className={`min-w-max whitespace-pre ${rowCls}`}>
                {line || ' '}
              </div>
            );
          })}
        </pre>
      </div>
    );
  }

  return (
    <div className="my-2 overflow-hidden rounded-lg border border-line-subtle bg-surface">
      {lang && (
        <div className="flex items-center justify-between border-b border-line-subtle bg-elevated/45 px-3 py-1 font-mono text-[10.5px] text-ink-muted">
          <span>{lang}</span>
        </div>
      )}
      <pre className="overflow-x-auto px-3 py-2.5 font-mono text-[12px] leading-[1.55] text-ink">
        <code>{code}</code>
      </pre>
    </div>
  );
}

const ALERT_META: Record<
  AlertKind,
  {
    label: string;
    borderCls: string;
    bgCls: string;
    titleCls: string;
    icon: ReactNode;
  }
> = {
  NOTE: {
    label: 'Note',
    borderCls: 'border-l-status-info border-status-info/25',
    bgCls: 'bg-status-info-soft/35',
    titleCls: 'text-status-info',
    icon: <Info className="h-3.5 w-3.5 shrink-0" />,
  },
  TIP: {
    label: 'Tip',
    borderCls: 'border-l-status-success border-status-success/25',
    bgCls: 'bg-status-success-soft/35',
    titleCls: 'text-status-success',
    icon: <Lightbulb className="h-3.5 w-3.5 shrink-0" />,
  },
  IMPORTANT: {
    label: 'Important',
    borderCls: 'border-l-status-paused border-status-paused/30',
    bgCls: 'bg-status-paused-soft/35',
    titleCls: 'text-status-paused',
    icon: <Flame className="h-3.5 w-3.5 shrink-0" />,
  },
  WARNING: {
    label: 'Warning',
    borderCls: 'border-l-status-attention border-status-attention/30',
    bgCls: 'bg-status-attention-soft/35',
    titleCls: 'text-status-attention',
    icon: <AlertTriangle className="h-3.5 w-3.5 shrink-0" />,
  },
  CAUTION: {
    label: 'Caution',
    borderCls: 'border-l-status-danger border-status-danger/30',
    bgCls: 'bg-status-danger-soft/35',
    titleCls: 'text-status-danger',
    icon: <OctagonAlert className="h-3.5 w-3.5 shrink-0" />,
  },
};

function renderMarkdownBlockList(blocks: MarkdownBlock[], keyPrefix: string): ReactNode[] {
  return blocks.map((blk, idx) => {
    const key = `${keyPrefix}-b${idx}`;

    switch (blk.type) {
      case 'heading': {
        const inline = renderInlineMarkdown(blk.text, `${key}-h`);
        switch (blk.level) {
          case 1:
            return (
              <h1
                key={key}
                className="mt-3 mb-2 border-b border-line-subtle pb-1.5 text-[16.5px] font-semibold tracking-tight text-ink first:mt-0"
              >
                {inline}
              </h1>
            );
          case 2:
            return (
              <h2
                key={key}
                className="mt-3 mb-1.5 border-b border-line-subtle pb-1 text-[14.8px] font-semibold tracking-tight text-ink first:mt-0"
              >
                {inline}
              </h2>
            );
          case 3:
            return (
              <h3
                key={key}
                className="mt-2.5 mb-1 text-[13.8px] font-semibold text-ink first:mt-0"
              >
                {inline}
              </h3>
            );
          case 4:
            return (
              <h4
                key={key}
                className="mt-2 mb-1 text-[13.2px] font-semibold text-ink first:mt-0"
              >
                {inline}
              </h4>
            );
          case 5:
            return (
              <h5
                key={key}
                className="mt-2 mb-0.5 text-[12.5px] font-semibold text-ink-secondary uppercase tracking-wide first:mt-0"
              >
                {inline}
              </h5>
            );
          default:
            return (
              <h6
                key={key}
                className="mt-1.5 mb-0.5 text-[12px] font-semibold text-ink-muted uppercase tracking-wide first:mt-0"
              >
                {inline}
              </h6>
            );
        }
      }

      case 'code':
        return <FencedCodeCard key={key} lang={blk.lang} code={blk.code} />;

      case 'hr':
        return <hr key={key} className="my-3 border-0 border-t border-line-subtle" />;

      case 'table':
        return (
          <div key={key} className="my-2.5 overflow-x-auto rounded-lg border border-line-subtle bg-surface/60">
            <table className="w-full border-collapse text-left text-[12.5px]">
              <thead>
                <tr className="border-b border-line bg-elevated/55">
                  {blk.headers.map((hdr, cIdx) => {
                    const align = blk.alignments[cIdx];
                    const alignCls =
                      align === 'center' ? 'text-center' : align === 'right' ? 'text-right' : 'text-left';
                    return (
                      <th
                        key={cIdx}
                        className={`px-3 py-1.5 font-semibold text-ink ${alignCls}`}
                      >
                        {renderInlineMarkdown(hdr, `${key}-th${cIdx}`)}
                      </th>
                    );
                  })}
                </tr>
              </thead>
              <tbody className="divide-y divide-line-subtle">
                {blk.rows.map((row, rIdx) => (
                  <tr key={rIdx} className="transition-colors hover:bg-elevated/30">
                    {row.map((cell, cIdx) => {
                      const align = blk.alignments[cIdx];
                      const alignCls =
                        align === 'center' ? 'text-center' : align === 'right' ? 'text-right' : 'text-left';
                      return (
                        <td
                          key={cIdx}
                          className={`px-3 py-1.5 align-top text-ink-secondary ${alignCls}`}
                        >
                          {renderInlineMarkdown(cell, `${key}-td${rIdx}-${cIdx}`)}
                        </td>
                      );
                    })}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        );

      case 'blockquote': {
        if (blk.alertKind) {
          const meta = ALERT_META[blk.alertKind];
          return (
            <div
              key={key}
              className={`my-2 rounded-lg border border-l-[3px] px-3.5 py-2.5 ${meta.borderCls} ${meta.bgCls}`}
            >
              <div className={`mb-1 flex items-center gap-1.5 text-[12px] font-semibold ${meta.titleCls}`}>
                {meta.icon}
                <span>{meta.label}</span>
              </div>
              <div className="space-y-1.5 text-[13px] text-ink">
                {renderMarkdownBlockList(blk.children, `${key}-al`)}
              </div>
            </div>
          );
        }
        return (
          <blockquote
            key={key}
            className="my-2 space-y-1.5 border-l-[3px] border-line-strong pl-3.5 text-[13px] text-ink-secondary"
          >
            {renderMarkdownBlockList(blk.children, `${key}-bq`)}
          </blockquote>
        );
      }

      case 'list': {
        const hasTasks = blk.items.some((it) => it.checked !== null);
        const ListTag = blk.ordered ? 'ol' : 'ul';
        const listCls = hasTasks
          ? 'my-1.5 space-y-1.5 pl-0.5 list-none'
          : blk.ordered
            ? 'my-1.5 list-decimal space-y-1 pl-5 marker:text-ink-muted'
            : 'my-1.5 list-disc space-y-1 pl-5 marker:text-ink-muted';

        return (
          <ListTag
            key={key}
            start={blk.ordered && blk.start !== 1 ? blk.start : undefined}
            className={listCls}
          >
            {blk.items.map((item, itIdx) => {
              const itemKey = `${key}-li${itIdx}`;
              if (item.checked !== null) {
                return (
                  <li key={itemKey} className="flex items-start gap-2">
                    <span
                      aria-hidden="true"
                      className={`mt-[3px] inline-flex h-3.5 w-3.5 shrink-0 items-center justify-center rounded-[4px] border ${
                        item.checked
                          ? 'border-status-success bg-status-success text-canvas'
                          : 'border-line-strong bg-surface'
                      }`}
                    >
                      {item.checked && <Check className="h-2.5 w-2.5 stroke-[3]" />}
                    </span>
                    <div className="min-w-0 flex-1">
                      {item.inlineText && (
                        <div className={item.checked ? 'text-ink-secondary' : 'text-ink'}>
                          {renderInlineMarkdown(item.inlineText, `${itemKey}-t`)}
                        </div>
                      )}
                      {item.children.length > 0 && (
                        <div className="mt-1">
                          {renderMarkdownBlockList(item.children, `${itemKey}-c`)}
                        </div>
                      )}
                    </div>
                  </li>
                );
              }

              return (
                <li key={itemKey} className="leading-[1.56] text-ink">
                  {item.inlineText && (
                    <div>{renderInlineMarkdown(item.inlineText, `${itemKey}-t`)}</div>
                  )}
                  {item.children.length > 0 && (
                    <div className="mt-1">
                      {renderMarkdownBlockList(item.children, `${itemKey}-c`)}
                    </div>
                  )}
                </li>
              );
            })}
          </ListTag>
        );
      }

      case 'paragraph':
      default:
        return (
          <p key={key} className="my-1.5 leading-[1.58] text-ink first:mt-0 last:mb-0 break-words">
            {renderInlineMarkdown(blk.text, `${key}-p`)}
          </p>
        );
    }
  });
}

function GitHubMarkdownBody({ text, depth = 0 }: { text: string; depth?: number }) {
  if (!text || !text.trim()) return null;

  const segments = depth <= MAX_BLOCK_DEPTH ? splitTopLevelDetailsBlocks(text) : [{ type: 'markdown' as const, content: text }];

  return (
    <div className="space-y-2">
      {segments.map((seg, idx) => {
        if (seg.type === 'details') {
          return (
            <DetailsAccordionCard
              key={`det-${depth}-${idx}`}
              defaultOpen={seg.defaultOpen}
              summaryRaw={seg.summaryRaw}
              bodyRaw={seg.bodyRaw}
              depth={depth}
            />
          );
        }
        const blocks = parseMarkdownBlocks(seg.content, depth);
        if (blocks.length === 0) return null;
        return (
          <div key={`md-${depth}-${idx}`} className="space-y-2">
            {renderMarkdownBlockList(blocks, `seg-${depth}-${idx}`)}
          </div>
        );
      })}
    </div>
  );
}

// ---------------------------------------------------------------------------
// Structured Event Card Renderers
// ---------------------------------------------------------------------------

function CIStatusCard({
  status,
  sha,
  statsLabel,
  checks,
  extraBody,
}: Extract<GitHubEventEnvelope, { kind: 'ci' }>) {
  const isFailure = status === 'failure';

  return (
    <div
      className={`my-1 overflow-hidden rounded-lg border ${
        isFailure
          ? 'border-status-danger/30 bg-status-danger-soft/20'
          : 'border-status-success/30 bg-status-success-soft/20'
      }`}
    >
      <div className="flex flex-wrap items-center justify-between gap-2 px-3 py-2">
        <div className="flex flex-wrap items-center gap-2">
          <span
            className={`inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[11.5px] font-semibold ${
              isFailure
                ? 'border-status-danger/35 bg-status-danger-soft text-status-danger'
                : 'border-status-success/35 bg-status-success-soft text-status-success'
            }`}
          >
            {isFailure ? (
              <XCircle className="h-3.5 w-3.5 shrink-0" />
            ) : (
              <CheckCircle2 className="h-3.5 w-3.5 shrink-0" />
            )}
            <span>{isFailure ? 'CI Failed' : 'CI Passed'}</span>
          </span>

          <span className="inline-flex items-center gap-1 rounded border border-line-subtle bg-elevated px-1.5 py-0.5 font-mono text-[11px] text-ink-secondary">
            <GitCommitHorizontal className="h-3 w-3 shrink-0 text-ink-muted" />
            <span>{sha}</span>
          </span>

          {statsLabel && (
            <span className="text-[12px] text-ink-secondary">{statsLabel}</span>
          )}
        </div>
      </div>

      {checks.length > 0 && (
        <div className="divide-y divide-line-subtle border-t border-line-subtle bg-surface/90">
          {checks.map((chk, idx) => {
            const conc = chk.conclusion.toLowerCase();
            const isCancelled = conc === 'cancelled' || conc === 'skipped';
            const isTimeout = conc === 'timed_out';

            return (
              <div
                key={`${chk.name}-${idx}`}
                className="flex items-start justify-between gap-3 px-3 py-2 text-[12.5px]"
              >
                <div className="flex min-w-0 flex-1 items-start gap-2">
                  {isCancelled ? (
                    <Slash className="mt-0.5 h-3.5 w-3.5 shrink-0 text-ink-muted" />
                  ) : isTimeout ? (
                    <Clock className="mt-0.5 h-3.5 w-3.5 shrink-0 text-status-attention" />
                  ) : (
                    <XCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-status-danger" />
                  )}
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="font-medium text-ink">{chk.name}</span>
                      <span
                        className={`rounded border px-1.5 py-0 font-mono text-[10.5px] ${
                          isCancelled
                            ? 'border-line-subtle bg-elevated text-ink-muted'
                            : isTimeout
                              ? 'border-status-attention/30 bg-status-attention-soft text-status-attention'
                              : 'border-status-danger/30 bg-status-danger-soft text-status-danger'
                        }`}
                      >
                        {chk.conclusion}
                      </span>
                    </div>
                    {chk.detail && (
                      <div className="mt-0.5 text-[11.8px] leading-snug text-ink-secondary break-words">
                        {renderInlineMarkdown(chk.detail, `ci-det-${idx}`)}
                      </div>
                    )}
                  </div>
                </div>

                {chk.url && (
                  <a
                    href={chk.url}
                    target="_blank"
                    rel="noopener noreferrer"
                    onClick={(e) => e.stopPropagation()}
                    className="inline-flex shrink-0 items-center gap-1 rounded-md border border-line-subtle bg-canvas px-2 py-0.5 text-[11px] font-medium text-ink-secondary transition-colors hover:border-line hover:text-ink"
                  >
                    <span>Logs</span>
                    <ExternalLink className="h-2.5 w-2.5" />
                  </a>
                )}
              </div>
            );
          })}
        </div>
      )}

      {extraBody && (
        <div className="border-t border-line-subtle bg-surface/60 px-3 py-2 text-[12.5px]">
          <GitHubMarkdownBody text={extraBody} />
        </div>
      )}
    </div>
  );
}

// ---------------------------------------------------------------------------
// Root Component
// ---------------------------------------------------------------------------

export function GitHubMarkdown({
  text,
  messageSource,
  reviewCommentUrl,
  className = '',
}: GitHubMarkdownProps) {
  const { cleaned } = cleanOutsideCodeFences(text);
  const safeReviewUrl = sanitizeSafeLinkUrl(reviewCommentUrl);

  if (!cleaned) {
    return null;
  }

  const envelope = detectGitHubEventEnvelope(cleaned, messageSource);

  return (
    <div className={`text-[13.4px] leading-[1.56] text-ink ${className}`}>
      {envelope?.kind === 'pr' ? (
        <div className="space-y-3">
          <div className="rounded-lg border border-line-subtle bg-surface/85 px-3.5 py-2.5">
            <div className="mb-1.5 flex flex-wrap items-center gap-1.5">
              <span className="inline-flex items-center gap-1 rounded-md border border-accent/35 bg-accent-soft px-2 py-0.5 font-mono text-[11px] font-semibold text-accent">
                <GitPullRequest className="h-3 w-3 shrink-0" />
                <span>PR #{envelope.number}</span>
              </span>
              <span className="inline-flex max-w-full items-center gap-1.5 rounded-md border border-line-subtle bg-elevated px-2 py-0.5 font-mono text-[11px] text-ink-secondary">
                <GitBranch className="h-3 w-3 shrink-0 text-ink-muted" />
                <span className="truncate">{envelope.headBranch}</span>
                <span className="text-ink-muted">→</span>
                <span className="truncate">{envelope.baseBranch}</span>
              </span>
            </div>
            <div className="text-[14px] font-semibold leading-snug text-ink">
              {envelope.title}
            </div>
          </div>
          {envelope.body && <GitHubMarkdownBody text={envelope.body} />}
        </div>
      ) : envelope?.kind === 'issue' ? (
        <div className="space-y-3">
          <div className="rounded-lg border border-line-subtle bg-surface/85 px-3.5 py-2.5">
            <div className="mb-1 flex flex-wrap items-center gap-1.5">
              <span className="inline-flex items-center gap-1 rounded-md border border-status-info/35 bg-status-info-soft px-2 py-0.5 font-mono text-[11px] font-semibold text-status-info">
                <CircleDot className="h-3 w-3 shrink-0" />
                <span>Issue #{envelope.number}</span>
              </span>
            </div>
            <div className="text-[14px] font-semibold leading-snug text-ink">
              {envelope.title}
            </div>
          </div>
          {envelope.body && <GitHubMarkdownBody text={envelope.body} />}
        </div>
      ) : envelope?.kind === 'branch' ? (
        <div className="space-y-2.5">
          <div className="rounded-lg border border-line-subtle bg-surface/85 px-3.5 py-2.5">
            <div className="mb-1.5 flex flex-wrap items-center gap-1.5">
              <span className="inline-flex items-center gap-1 rounded-md border border-line-subtle bg-elevated px-2 py-0.5 font-mono text-[11px] font-medium text-ink-secondary">
                <GitBranch className="h-3 w-3 shrink-0 text-ink-muted" />
                <span>{envelope.branch}</span>
              </span>
              <span className="inline-flex items-center gap-1 rounded-md border border-line-subtle bg-canvas px-1.5 py-0.5 font-mono text-[11px] text-ink-muted">
                <GitCommitHorizontal className="h-3 w-3 shrink-0" />
                <span>{envelope.sha}</span>
              </span>
            </div>
            <div className="text-[13.5px] font-semibold leading-snug text-ink">
              {envelope.title}
            </div>
          </div>
          {envelope.body && <GitHubMarkdownBody text={envelope.body} />}
        </div>
      ) : envelope?.kind === 'ci' ? (
        <CIStatusCard {...envelope} />
      ) : envelope?.kind === 'review' ? (
        <div className="space-y-2">
          <div className="flex flex-wrap items-center gap-2">
            {envelope.verdict === 'approved' ? (
              <span className="inline-flex items-center gap-1.5 rounded-full border border-status-success/35 bg-status-success-soft px-2.5 py-0.5 text-[11.5px] font-semibold text-status-success">
                <CheckCircle2 className="h-3.5 w-3.5 shrink-0" />
                <span>{envelope.label}</span>
              </span>
            ) : envelope.verdict === 'changes_requested' ? (
              <span className="inline-flex items-center gap-1.5 rounded-full border border-status-attention/35 bg-status-attention-soft px-2.5 py-0.5 text-[11.5px] font-semibold text-status-attention">
                <AlertCircle className="h-3.5 w-3.5 shrink-0" />
                <span>{envelope.label}</span>
              </span>
            ) : (
              <span className="inline-flex items-center gap-1.5 rounded-full border border-line-subtle bg-elevated px-2.5 py-0.5 text-[11.5px] font-medium text-ink-secondary">
                <MessageSquare className="h-3 w-3 shrink-0" />
                <span>{envelope.label}</span>
              </span>
            )}
          </div>
          {envelope.body && <GitHubMarkdownBody text={envelope.body} />}
        </div>
      ) : envelope?.kind === 'inline_comment' ? (
        <div className="space-y-2">
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-line-subtle bg-surface px-2.5 py-1.5">
            <div className="flex min-w-0 items-center gap-1.5 font-mono text-[11.8px]">
              <FileCode2 className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
              <span className="truncate text-ink">{envelope.filePath}</span>
              {envelope.lineNumber && (
                <span className="shrink-0 rounded bg-elevated px-1.5 py-0 text-[11px] font-semibold text-accent">
                  L{envelope.lineNumber}
                </span>
              )}
            </div>
            {safeReviewUrl && (
              <a
                href={safeReviewUrl}
                target="_blank"
                rel="noopener noreferrer"
                onClick={(e) => e.stopPropagation()}
                className="inline-flex shrink-0 items-center gap-1 text-[11px] text-ink-muted transition-colors hover:text-ink"
              >
                <span>GitHub</span>
                <ExternalLink className="h-2.5 w-2.5" />
              </a>
            )}
          </div>
          {envelope.body && <GitHubMarkdownBody text={envelope.body} />}
        </div>
      ) : (
        <div className="space-y-1.5">
          <GitHubMarkdownBody text={cleaned} />
          {safeReviewUrl && (
            <div className="pt-0.5">
              <a
                href={safeReviewUrl}
                target="_blank"
                rel="noopener noreferrer"
                onClick={(e) => e.stopPropagation()}
                className="inline-flex items-center gap-1 text-[11px] text-ink-muted transition-colors hover:text-ink"
              >
                <span>Ver comentário no GitHub</span>
                <ExternalLink className="h-2.5 w-2.5" />
              </a>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
