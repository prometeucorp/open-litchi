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

interface DiffPreviewPanelProps {
  session: Session;
  previews: Preview[];
  artifacts: Artifact[];
  diff: SessionDiffResponse | null;
  diffLoading: boolean;
  diffError: string | null;
  onRefreshDiff: () => void;
  onOpenImage: (image: LightboxImage) => void;
}

interface ParsedDiffFile {
  header: string;
  path: string;
  additions: number;
  deletions: number;
  lines: string[];
}

function parseUnifiedDiff(raw: string): ParsedDiffFile[] {
  if (!raw || !raw.trim()) return [];
  const allLines = raw.replace(/\r\n/g, '\n').split('\n');
  const files: ParsedDiffFile[] = [];
  let current: ParsedDiffFile | null = null;

  for (const line of allLines) {
    if (line.startsWith('diff --git ')) {
      if (current) files.push(current);
      const match = line.match(/^diff --git a\/(.+?) b\/(.+)$/);
      current = {
        header: line,
        path: match ? match[2] : line.slice('diff --git '.length),
        additions: 0,
        deletions: 0,
        lines: [line],
      };
      continue;
    }

    if (!current) {
      current = {
        header: 'diff',
        path: 'alterações',
        additions: 0,
        deletions: 0,
        lines: [],
      };
    }

    if (line.startsWith('+') && !line.startsWith('+++')) {
      current.additions++;
    } else if (line.startsWith('-') && !line.startsWith('---')) {
      current.deletions++;
    }
    current.lines.push(line);
  }

  if (current) files.push(current);
  return files;
}

function DiffFileBlock({ file }: { file: ParsedDiffFile }) {
  const [open, setOpen] = useState(true);

  return (
    <div className="overflow-hidden rounded-lg border border-zinc-800/90 bg-zinc-950">
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        className="flex w-full items-center justify-between gap-2 border-b border-zinc-800/80 bg-[#0d0f14] px-3 py-2 text-left transition hover:bg-zinc-900"
      >
        <div className="flex items-center gap-2 min-w-0">
          {open ? (
            <ChevronDown className="h-3.5 w-3.5 shrink-0 text-zinc-500" />
          ) : (
            <ChevronRight className="h-3.5 w-3.5 shrink-0 text-zinc-500" />
          )}
          <FileCode2 className="h-3.5 w-3.5 shrink-0 text-zinc-400" />
          <span className="truncate font-mono text-xs font-medium text-zinc-200">{file.path}</span>
        </div>
        <div className="flex shrink-0 items-center gap-2 font-mono text-[11px] tabular-nums">
          <span className="text-emerald-400">+{file.additions}</span>
          <span className="text-rose-400">-{file.deletions}</span>
        </div>
      </button>

      {open && (
        <div className="overflow-x-auto font-mono text-[11px] leading-[1.55]">
          {file.lines.map((line, idx) => {
            let rowClass = 'text-zinc-300';
            if (line.startsWith('@@')) {
              rowClass = 'bg-sky-500/10 text-sky-300';
            } else if (line.startsWith('+++') || line.startsWith('---') || line.startsWith('diff --git') || line.startsWith('index ')) {
              rowClass = 'bg-zinc-900/70 text-zinc-400';
            } else if (line.startsWith('+')) {
              rowClass = 'bg-emerald-500/12 text-emerald-200';
            } else if (line.startsWith('-')) {
              rowClass = 'bg-rose-500/12 text-rose-200';
            }
            return (
              <div key={idx} className={`whitespace-pre px-3 ${rowClass}`}>
                {line || ' '}
              </div>
            );
          })}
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
  onRefreshDiff,
  onOpenImage,
}: DiffPreviewPanelProps) {
  const parsedFiles = useMemo(() => parseUnifiedDiff(diff?.diff || ''), [diff?.diff]);
  const branchName = diff?.branch || session.branch_name || 'main';
  const changedFiles = diff?.changed_files || [];

  return (
    <div className="flex h-full min-h-0 flex-col overflow-y-auto bg-zinc-950 p-4 space-y-6">
      {/* 1. Active HTTP Previews */}
      <section>
        <div className="mb-2.5 flex items-center justify-between">
          <h3 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-zinc-400">
            <Globe className="h-3.5 w-3.5 text-emerald-400" />
            Previews HTTP
          </h3>
          <span className="font-mono text-[10px] text-zinc-500 tabular-nums">
            {previews.length} ativo(s)
          </span>
        </div>

        {previews.length === 0 ? (
          <div className="rounded-lg border border-dashed border-zinc-800 bg-[#0c0d10] px-4 py-4 text-xs text-zinc-500">
            Nenhuma porta registrada ainda. Quando o agente chamar{' '}
            <code className="font-mono text-zinc-300">litchi_register_preview</code> ou subir um
            serviço do <code className="font-mono text-zinc-300">litchi.yaml</code>, o link aparecerá aqui.
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            {previews.map((prev) => {
              const href = previewUrl(session.id, prev.vm_port, prev.path);
              return (
                <a
                  key={prev.id || `${prev.session_id}-${prev.vm_port}`}
                  href={href}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="group flex items-center justify-between gap-3 rounded-xl border border-zinc-800 bg-[#0d0f14] p-3 transition hover:border-emerald-500/45 hover:bg-emerald-500/[0.04]"
                >
                  <div className="min-w-0">
                    <div className="flex items-center gap-2">
                      <span
                        className={`h-2 w-2 shrink-0 rounded-full ${
                          prev.active ? 'bg-emerald-400' : 'bg-zinc-600'
                        }`}
                      />
                      <span className="truncate text-xs font-semibold text-zinc-100">
                        {prev.name || `Serviço :${prev.vm_port}`}
                      </span>
                      <span className="rounded bg-zinc-900 px-1.5 py-0.5 font-mono text-[10px] text-emerald-400">
                        :{prev.vm_port}
                      </span>
                    </div>
                    <div className="mt-1 truncate font-mono text-[10px] text-zinc-500 group-hover:text-zinc-400">
                      {href}
                    </div>
                  </div>
                  <ExternalLink className="h-4 w-4 shrink-0 text-zinc-500 transition group-hover:text-emerald-400" />
                </a>
              );
            })}
          </div>
        )}
      </section>

      {/* 2. Git Diff */}
      <section>
        <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <h3 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-zinc-400">
              <FileDiff className="h-3.5 w-3.5 text-sky-400" />
              Git Diff
            </h3>
            <span className="inline-flex items-center gap-1 rounded-md border border-zinc-800 bg-zinc-900 px-2 py-0.5 font-mono text-[10px] text-zinc-300">
              <GitBranch className="h-3 w-3 text-emerald-400" />
              {branchName}
            </span>
          </div>

          <button
            type="button"
            onClick={onRefreshDiff}
            disabled={diffLoading}
            className="inline-flex items-center gap-1.5 rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1 text-[11px] font-medium text-zinc-200 transition hover:border-zinc-700 hover:bg-zinc-800 disabled:opacity-50"
          >
            {diffLoading ? (
              <Loader2 className="h-3 w-3 animate-spin" />
            ) : (
              <RefreshCw className="h-3 w-3" />
            )}
            Atualizar Diff
          </button>
        </div>

        {diffError && (
          <div className="mb-3 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
            {diffError}
          </div>
        )}

        {changedFiles.length > 0 && (
          <div className="mb-3 flex flex-wrap gap-1.5">
            {changedFiles.map((f) => (
              <span
                key={f}
                className="rounded border border-zinc-800 bg-zinc-900/90 px-2 py-0.5 font-mono text-[10px] text-zinc-300"
              >
                {f}
              </span>
            ))}
          </div>
        )}

        {parsedFiles.length > 0 ? (
          <div className="space-y-3">
            {parsedFiles.map((file, i) => (
              <DiffFileBlock key={`${file.path}-${i}`} file={file} />
            ))}
          </div>
        ) : diff && !diffLoading ? (
          <div className="rounded-lg border border-dashed border-zinc-800 bg-[#0c0d10] px-4 py-5 text-center text-xs text-zinc-500">
            Nenhuma alteração git pendente nesta branch ainda.
          </div>
        ) : !diffLoading ? (
          <div className="rounded-lg border border-dashed border-zinc-800 bg-[#0c0d10] px-4 py-5 text-center text-xs text-zinc-500">
            Clique em <strong className="text-zinc-300">Atualizar Diff</strong> para inspecionar as
            mudanças da VM.
          </div>
        ) : (
          <div className="flex items-center justify-center gap-2 rounded-lg border border-zinc-800 bg-[#0c0d10] px-4 py-6 text-xs text-zinc-400">
            <Loader2 className="h-4 w-4 animate-spin text-emerald-400" />
            Carregando git diff da VM…
          </div>
        )}
      </section>

      {/* 3. Artifacts Gallery */}
      <section>
        <div className="mb-2.5 flex items-center justify-between">
          <h3 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-zinc-400">
            <ImageIcon className="h-3.5 w-3.5 text-amber-400" />
            Artefatos & Evidências
          </h3>
          <span className="font-mono text-[10px] text-zinc-500 tabular-nums">
            {artifacts.length} arquivo(s)
          </span>
        </div>

        {artifacts.length === 0 ? (
          <div className="rounded-lg border border-dashed border-zinc-800 bg-[#0c0d10] px-4 py-4 text-xs text-zinc-500">
            Screenshots, logs e relatórios anexados durante a sessão aparecerão nesta galeria.
          </div>
        ) : (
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
                    className="group overflow-hidden rounded-xl border border-zinc-800 bg-[#0d0f14] text-left transition hover:border-emerald-500/50"
                  >
                    <div className="aspect-video w-full overflow-hidden bg-zinc-950">
                      <img
                        src={url}
                        alt={art.name}
                        loading="lazy"
                        className="h-full w-full object-cover transition duration-200 group-hover:scale-[1.02]"
                      />
                    </div>
                    <div className="flex items-center justify-between gap-2 px-3 py-2">
                      <span className="truncate font-mono text-[11px] font-medium text-zinc-200">
                        {art.name}
                      </span>
                      <span className="shrink-0 font-mono text-[10px] text-zinc-500 tabular-nums">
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
                  className="flex items-center justify-between gap-3 rounded-xl border border-zinc-800 bg-[#0d0f14] p-3 transition hover:border-zinc-700 hover:bg-zinc-900"
                >
                  <div className="flex items-center gap-2.5 min-w-0">
                    <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-zinc-800 bg-zinc-900 text-sky-400">
                      <FileText className="h-4 w-4" />
                    </div>
                    <div className="min-w-0">
                      <div className="truncate font-mono text-xs font-medium text-zinc-200">
                        {art.name}
                      </div>
                      <div className="mt-0.5 flex items-center gap-2 font-mono text-[10px] text-zinc-500 tabular-nums">
                        <span>{art.kind || art.mime_type}</span>
                        <span>•</span>
                        <span>{formatBytes(art.size_bytes)}</span>
                        <span>•</span>
                        <span>{formatClock(art.created_at)}</span>
                      </div>
                    </div>
                  </div>
                  <ExternalLink className="h-3.5 w-3.5 shrink-0 text-zinc-500" />
                </a>
              );
            })}
          </div>
        )}
      </section>
    </div>
  );
}
