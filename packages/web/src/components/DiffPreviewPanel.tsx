import { useMemo, useState } from 'react';
import {
  ChevronDown,
  ChevronRight,
  ExternalLink,
  FileCode2,
  FileDiff,
  FileText,
  GitBranch,
  Globe,
  Image as ImageIcon,
  Loader2,
  RefreshCw,
} from 'lucide-react';
import type { Artifact, Preview, Session, SessionDiffResponse } from '../types/api';
import { artifactUrl, formatBytes, formatClock, previewUrl } from '../lib/format';
import type { LightboxImage } from './ArtifactLightbox';
import { Badge, Button, EmptyState, StatusDot } from './ui';

interface DiffPreviewPanelProps {
  session: Session;
  previews: Preview[];
  artifacts: Artifact[];
  diff: SessionDiffResponse | null;
  diffLoading: boolean;
  diffError: string | null;
  mode?: 'changes' | 'previews';
  onRefreshDiff: () => void;
  onOpenImage: (image: LightboxImage) => void;
}

type DiffRowKind = 'hunk' | 'add' | 'del' | 'ctx';

interface ParsedDiffRow {
  kind: DiffRowKind;
  oldNum: number | null;
  newNum: number | null;
  text: string;
}

export interface ParsedDiffFile {
  path: string;
  status: 'modified' | 'added' | 'deleted' | 'renamed';
  additions: number;
  deletions: number;
  rows: ParsedDiffRow[];
}

export function parseUnifiedDiff(raw: string): ParsedDiffFile[] {
  if (!raw || !raw.trim()) return [];
  const allLines = raw.replace(/\r\n/g, '\n').split('\n');
  const files: ParsedDiffFile[] = [];
  let current: ParsedDiffFile | null = null;
  let oldLine = 0;
  let newLine = 0;
  let inHunk = false;

  const pushCurrent = () => {
    if (current) {
      files.push(current);
    }
  };

  for (const line of allLines) {
    if (line.startsWith('diff --git ')) {
      pushCurrent();
      const match = line.match(/^diff --git a\/(.+?) b\/(.+)$/);
      current = {
        path: match ? match[2] : line.slice('diff --git '.length),
        status: 'modified',
        additions: 0,
        deletions: 0,
        rows: [],
      };
      inHunk = false;
      continue;
    }

    if (!current) {
      if (!line.trim()) continue;
      current = {
        path: 'changes',
        status: 'modified',
        additions: 0,
        deletions: 0,
        rows: [],
      };
    }

    // Metadata lines stripped from rendered diff body
    if (!inHunk) {
      if (line.startsWith('new file mode')) {
        current.status = 'added';
        continue;
      }
      if (line.startsWith('deleted file mode')) {
        current.status = 'deleted';
        continue;
      }
      if (line.startsWith('rename from ') || line.startsWith('rename to ')) {
        current.status = 'renamed';
        if (line.startsWith('rename to ')) {
          current.path = line.slice('rename to '.length).trim();
        }
        continue;
      }
      if (
        line.startsWith('index ') ||
        line.startsWith('old mode') ||
        line.startsWith('new mode') ||
        line.startsWith('similarity index') ||
        line.startsWith('dissimilarity index') ||
        line.startsWith('--- ') ||
        line.startsWith('+++ ')
      ) {
        continue;
      }
    }

    if (line.startsWith('@@')) {
      const m = line.match(/^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/);
      if (m) {
        oldLine = Number.parseInt(m[1], 10);
        newLine = Number.parseInt(m[2], 10);
      }
      inHunk = true;
      current.rows.push({
        kind: 'hunk',
        oldNum: null,
        newNum: null,
        text: line,
      });
      continue;
    }

    if (line.startsWith('\\ No newline at end of file')) {
      continue;
    }

    if (!inHunk) {
      if (line.startsWith('Binary files ')) {
        current.rows.push({
          kind: 'hunk',
          oldNum: null,
          newNum: null,
          text: line,
        });
      }
      continue;
    }

    if (line.startsWith('+')) {
      current.additions++;
      current.rows.push({
        kind: 'add',
        oldNum: null,
        newNum: newLine++,
        text: line.slice(1),
      });
    } else if (line.startsWith('-')) {
      current.deletions++;
      current.rows.push({
        kind: 'del',
        oldNum: oldLine++,
        newNum: null,
        text: line.slice(1),
      });
    } else {
      const content = line.startsWith(' ') ? line.slice(1) : line;
      current.rows.push({
        kind: 'ctx',
        oldNum: oldLine++,
        newNum: newLine++,
        text: content,
      });
    }
  }

  pushCurrent();
  return files;
}

function splitFilePath(fullPath: string): { dir: string; name: string } {
  const idx = fullPath.lastIndexOf('/');
  if (idx === -1) return { dir: '', name: fullPath };
  return { dir: fullPath.slice(0, idx + 1), name: fullPath.slice(idx + 1) };
}

function DiffFileCard({ file, index }: { file: ParsedDiffFile; index: number }) {
  const [open, setOpen] = useState(true);
  const { dir, name } = splitFilePath(file.path);

  return (
    <div
      id={`diff-file-${index}`}
      className="overflow-hidden rounded-lg border border-line bg-surface"
    >
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        className="flex w-full items-center justify-between gap-3 border-b border-line-subtle bg-rail/65 px-3 py-2 text-left transition-colors cursor-pointer hover:bg-elevated/60"
      >
        <div className="flex min-w-0 items-center gap-2">
          {open ? (
            <ChevronDown className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
          ) : (
            <ChevronRight className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
          )}
          <FileCode2 className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
          <span className="truncate font-mono text-[12px]">
            {dir && <span className="text-ink-muted">{dir}</span>}
            <span className="font-medium text-ink">{name}</span>
          </span>
          {file.status !== 'modified' && (
            <Badge
              tone={
                file.status === 'added'
                  ? 'success'
                  : file.status === 'deleted'
                    ? 'danger'
                    : 'info'
              }
              size="sm"
            >
              {file.status === 'added'
                ? 'New'
                : file.status === 'deleted'
                  ? 'Deleted'
                  : 'Renamed'}
            </Badge>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-2 font-mono text-[11px] font-medium tabular-nums">
          {file.additions > 0 && <span className="text-status-success">+{file.additions}</span>}
          {file.deletions > 0 && <span className="text-status-danger">-{file.deletions}</span>}
        </div>
      </button>

      {open && (
        <div className="overflow-x-auto bg-canvas font-mono text-[11.5px] leading-[1.55]">
          {file.rows.length === 0 ? (
            <div className="px-4 py-3 text-[12px] text-ink-muted">No textual diff available.</div>
          ) : (
            <table className="w-full border-collapse">
              <tbody>
                {file.rows.map((row, idx) => {
                  if (row.kind === 'hunk') {
                    return (
                      <tr key={idx} className="bg-status-info-soft text-status-info">
                        <td className="w-10 select-none border-r border-line-subtle px-2 py-0.5 text-right text-[10.5px] opacity-70">
                          ···
                        </td>
                        <td className="w-10 select-none border-r border-line-subtle px-2 py-0.5 text-right text-[10.5px] opacity-70">
                          ···
                        </td>
                        <td className="whitespace-pre px-3 py-0.5 text-[11px]">{row.text}</td>
                      </tr>
                    );
                  }

                  const isAdd = row.kind === 'add';
                  const isDel = row.kind === 'del';
                  const rowBg = isAdd
                    ? 'bg-status-success-soft'
                    : isDel
                      ? 'bg-status-danger-soft'
                      : '';
                  const gutterClass = isAdd
                    ? 'text-status-success/80'
                    : isDel
                      ? 'text-status-danger/80'
                      : 'text-ink-muted/65';
                  const prefix = isAdd ? '+' : isDel ? '-' : ' ';
                  const prefixClass = isAdd
                    ? 'text-status-success'
                    : isDel
                      ? 'text-status-danger'
                      : 'text-transparent';
                  const codeClass = isAdd || isDel ? 'text-ink' : 'text-ink-secondary';

                  return (
                    <tr key={idx} className={rowBg}>
                      <td
                        className={`w-10 select-none border-r border-line-subtle px-2 text-right text-[10.5px] tabular-nums ${gutterClass}`}
                      >
                        {row.oldNum ?? ''}
                      </td>
                      <td
                        className={`w-10 select-none border-r border-line-subtle px-2 text-right text-[10.5px] tabular-nums ${gutterClass}`}
                      >
                        {row.newNum ?? ''}
                      </td>
                      <td className={`whitespace-pre px-2.5 ${codeClass}`}>
                        <span className={`mr-1.5 inline-block select-none font-semibold ${prefixClass}`}>
                          {prefix}
                        </span>
                        {row.text || ' '}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          )}
        </div>
      )}
    </div>
  );
}

export function DiffPreviewPanel({
  session,
  previews,
  artifacts,
  diff,
  diffLoading,
  diffError,
  mode = 'changes',
  onRefreshDiff,
  onOpenImage,
}: DiffPreviewPanelProps) {
  const parsedFiles = useMemo(() => parseUnifiedDiff(diff?.diff || ''), [diff?.diff]);
  const branchName = diff?.branch || session.branch_name || 'main';

  const totals = useMemo(() => {
    let additions = 0;
    let deletions = 0;
    for (const f of parsedFiles) {
      additions += f.additions;
      deletions += f.deletions;
    }
    return {
      files: parsedFiles.length || diff?.changed_files?.length || 0,
      additions,
      deletions,
    };
  }, [parsedFiles, diff?.changed_files]);

  if (mode === 'previews') {
    const hasNothing = previews.length === 0 && artifacts.length === 0;

    return (
      <div className="flex h-full min-h-0 flex-col overflow-y-auto bg-canvas">
        {hasNothing ? (
          <div className="flex flex-1 items-center justify-center">
            <EmptyState
              icon={<Globe className="h-5 w-5" />}
              title="No previews or artifacts yet"
              description="Live web previews and captured screenshots will appear here as the agent works."
            />
          </div>
        ) : (
          <div className="space-y-6 p-4">
            {/* Live Previews */}
            {previews.length > 0 && (
              <section>
                <div className="mb-2.5 flex items-center justify-between">
                  <h3 className="text-[12px] font-semibold tracking-tight text-ink-secondary">
                    Live Previews
                  </h3>
                  <span className="font-mono text-[11px] text-ink-muted tabular-nums">
                    {previews.length}
                  </span>
                </div>

                <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                  {previews.map((prev) => {
                    const href = previewUrl(session.id, prev.vm_port, prev.path);
                    return (
                      <a
                        key={prev.id || `${prev.session_id}-${prev.vm_port}`}
                        href={href}
                        target="_blank"
                        rel="noopener noreferrer"
                        className="group flex items-center justify-between gap-3 rounded-xl border border-line bg-surface p-3.5 transition-colors hover:border-line-strong hover:bg-elevated/40"
                      >
                        <div className="min-w-0">
                          <div className="flex items-center gap-2">
                            <StatusDot tone={prev.active ? 'success' : 'neutral'} size="sm" />
                            <span className="truncate text-[13px] font-medium text-ink">
                              {prev.name || `Preview :${prev.vm_port}`}
                            </span>
                            <span className="rounded bg-elevated px-1.5 py-0.5 font-mono text-[10.5px] text-ink-secondary tabular-nums">
                              :{prev.vm_port}
                            </span>
                          </div>
                          <div className="mt-1 truncate font-mono text-[11px] text-ink-muted">
                            {href}
                          </div>
                        </div>
                        <ExternalLink className="h-4 w-4 shrink-0 text-ink-muted transition-colors group-hover:text-ink" />
                      </a>
                    );
                  })}
                </div>
              </section>
            )}

            {/* Artifacts & Screenshots */}
            {artifacts.length > 0 && (
              <section>
                <div className="mb-2.5 flex items-center justify-between">
                  <h3 className="text-[12px] font-semibold tracking-tight text-ink-secondary">
                    Artifacts &amp; Screenshots
                  </h3>
                  <span className="font-mono text-[11px] text-ink-muted tabular-nums">
                    {artifacts.length}
                  </span>
                </div>

                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  {artifacts.map((art) => {
                    const url = artifactUrl(art.id, art.url);
                    const isImage = (art.mime_type || '').startsWith('image/');

                    if (isImage) {
                      return (
                        <button
                          key={art.id}
                          type="button"
                          onClick={() =>
                            onOpenImage({
                              url,
                              name: art.name,
                              mimeType: art.mime_type,
                              sizeBytes: art.size_bytes,
                              createdAt: art.created_at,
                            })
                          }
                          className="group overflow-hidden rounded-xl border border-line bg-surface text-left transition-colors cursor-pointer hover:border-line-strong"
                        >
                          <div className="aspect-video w-full overflow-hidden bg-rail">
                            <img
                              src={url}
                              alt={art.name}
                              loading="lazy"
                              className="h-full w-full object-cover transition duration-200 group-hover:scale-[1.02]"
                            />
                          </div>
                          <div className="flex items-center justify-between gap-2 px-3 py-2">
                            <span className="inline-flex min-w-0 items-center gap-1.5 truncate font-mono text-[11.5px] font-medium text-ink">
                              <ImageIcon className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                              <span className="truncate">{art.name}</span>
                            </span>
                            <span className="shrink-0 font-mono text-[10.5px] text-ink-muted tabular-nums">
                              {formatBytes(art.size_bytes)}
                            </span>
                          </div>
                        </button>
                      );
                    }

                    return (
                      <a
                        key={art.id}
                        href={url}
                        target="_blank"
                        rel="noopener noreferrer"
                        className="group flex items-center justify-between gap-3 rounded-xl border border-line bg-surface p-3 transition-colors hover:border-line-strong hover:bg-elevated/40"
                      >
                        <div className="flex min-w-0 items-center gap-2.5">
                          <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-line-subtle bg-rail text-ink-secondary">
                            <FileText className="h-4 w-4" />
                          </div>
                          <div className="min-w-0">
                            <div className="truncate font-mono text-[12px] font-medium text-ink">
                              {art.name}
                            </div>
                            <div className="mt-0.5 flex items-center gap-1.5 font-mono text-[10.5px] text-ink-muted tabular-nums">
                              <span>{formatBytes(art.size_bytes)}</span>
                              <span>·</span>
                              <span>{formatClock(art.created_at)}</span>
                            </div>
                          </div>
                        </div>
                        <ExternalLink className="h-3.5 w-3.5 shrink-0 text-ink-muted transition-colors group-hover:text-ink" />
                      </a>
                    );
                  })}
                </div>
              </section>
            )}
          </div>
        )}
      </div>
    );
  }

  // Default: 'changes' mode (GitHub-style diff viewer)
  return (
    <div className="flex h-full min-h-0 flex-col bg-canvas">
      {/* Top Diff Toolbar */}
      <div className="flex h-10 shrink-0 items-center justify-between gap-2 border-b border-line-subtle bg-canvas px-4">
        <div className="flex min-w-0 items-center gap-2.5">
          <span className="inline-flex min-w-0 items-center gap-1.5 rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[11px] text-ink-secondary">
            <GitBranch className="h-3 w-3 shrink-0 text-ink-muted" />
            <span className="truncate">{branchName}</span>
          </span>

          {totals.files > 0 && (
            <div className="flex items-center gap-2 text-[12px] text-ink-secondary tabular-nums">
              <span>
                {totals.files} {totals.files === 1 ? 'file' : 'files'}
              </span>
              <span className="font-mono text-[11.5px] font-medium text-status-success">
                +{totals.additions}
              </span>
              <span className="font-mono text-[11.5px] font-medium text-status-danger">
                -{totals.deletions}
              </span>
            </div>
          )}
        </div>

        <Button
          variant="ghost"
          size="xs"
          onClick={onRefreshDiff}
          disabled={diffLoading}
          icon={
            diffLoading ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <RefreshCw className="h-3.5 w-3.5" />
            )
          }
        >
          Refresh
        </Button>
      </div>

      {/* Diff Content */}
      <div className="min-h-0 flex-1 overflow-y-auto p-4">
        {diffError && (
          <div className="mb-4 rounded-lg border border-status-danger/35 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
            {diffError}
          </div>
        )}

        {diffLoading && parsedFiles.length === 0 ? (
          <div className="flex h-full flex-col items-center justify-center gap-2.5 py-14 text-[13px] text-ink-secondary">
            <Loader2 className="h-5 w-5 animate-spin text-ink-muted" />
            <span>Loading file changes…</span>
          </div>
        ) : parsedFiles.length > 0 ? (
          <div className="space-y-4">
            {/* File Jump Bar */}
            {parsedFiles.length > 1 && (
              <div className="flex flex-wrap items-center gap-1.5">
                {parsedFiles.map((file, idx) => {
                  const { name } = splitFilePath(file.path);
                  return (
                    <button
                      key={`${file.path}-${idx}`}
                      type="button"
                      onClick={() => {
                        document
                          .getElementById(`diff-file-${idx}`)
                          ?.scrollIntoView({ behavior: 'smooth', block: 'start' });
                      }}
                      title={file.path}
                      className="inline-flex items-center gap-1.5 rounded-md border border-line-subtle bg-surface px-2 py-1 font-mono text-[11px] text-ink-secondary transition-colors cursor-pointer hover:border-line-strong hover:bg-elevated hover:text-ink"
                    >
                      <span className="max-w-[180px] truncate">{name}</span>
                      <span className="text-[10px] text-status-success tabular-nums">
                        +{file.additions}
                      </span>
                      <span className="text-[10px] text-status-danger tabular-nums">
                        -{file.deletions}
                      </span>
                    </button>
                  );
                })}
              </div>
            )}

            {/* Collapsible File Cards */}
            <div className="space-y-3">
              {parsedFiles.map((file, idx) => (
                <DiffFileCard key={`${file.path}-${idx}`} file={file} index={idx} />
              ))}
            </div>
          </div>
        ) : (
          <div className="flex h-full items-center justify-center">
            <EmptyState
              icon={<FileDiff className="h-5 w-5" />}
              title="No file changes yet"
              description="Code changes on this branch will appear here as the agent edits files."
              action={
                <Button
                  variant="secondary"
                  size="sm"
                  onClick={onRefreshDiff}
                  icon={<RefreshCw className="h-3.5 w-3.5" />}
                >
                  Refresh
                </Button>
              }
            />
          </div>
        )}
      </div>
    </div>
  );
}
