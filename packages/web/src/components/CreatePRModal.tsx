import { useEffect, useRef, useState, type FormEvent } from 'react';
import { GitBranch, GitPullRequest, Loader2, X } from 'lucide-react';
import type { CreatePRRequest, Session } from '../types/api';
import { sessionDisplayTitle } from '../lib/format';

interface CreatePRModalProps {
  open: boolean;
  session: Session | null;
  onClose: () => void;
  onSubmit: (req: CreatePRRequest) => Promise<void>;
}

export function CreatePRModal({ open, session, onClose, onSubmit }: CreatePRModalProps) {
  const [title, setTitle] = useState('');
  const [body, setBody] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const sessionId = session?.id ?? null;
  const sessionRef = useRef(session);
  sessionRef.current = session;

  useEffect(() => {
    if (!open || !sessionId) return;
    const current = sessionRef.current;
    if (!current) return;
    setTitle(sessionDisplayTitle(current));
    setBody(
      `Alterações geradas automaticamente na sessão Open Litchi \`${current.id.slice(0, 8)}\`.\n\n**Prompt:**\n${current.prompt}`,
    );
    setError(null);
  }, [open, sessionId]);

  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !submitting) onClose();
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [open, submitting, onClose]);

  if (!open || !session) return null;

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setSubmitting(true);
    setError(null);
    try {
      await onSubmit({
        title: title.trim() || undefined,
        body: body.trim() || undefined,
      });
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Falha ao abrir Pull Request');
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4 backdrop-blur-sm"
      onClick={() => !submitting && onClose()}
      role="dialog"
      aria-modal="true"
      aria-label="Abrir Pull Request"
    >
      <div
        className="w-full max-w-lg overflow-hidden rounded-xl border border-zinc-800 bg-[#0c0d10] shadow-2xl"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="flex items-center justify-between border-b border-zinc-800 px-5 py-4">
          <div className="flex items-center gap-2.5">
            <div className="flex h-8 w-8 items-center justify-center rounded-lg border border-emerald-500/35 bg-emerald-500/10 text-emerald-400">
              <GitPullRequest className="h-4 w-4" />
            </div>
            <div>
              <h2 className="text-sm font-semibold text-zinc-100">Abrir Pull Request</h2>
              <p className="flex items-center gap-1 font-mono text-[11px] text-zinc-400">
                <GitBranch className="h-3 w-3 text-emerald-400" />
                {session.branch_name || `litchi/${session.id.slice(0, 8)}`} →{' '}
                {session.default_branch || 'main'}
              </p>
            </div>
          </div>
          <button
            type="button"
            onClick={onClose}
            disabled={submitting}
            className="rounded-md p-1 text-zinc-400 hover:bg-zinc-900 hover:text-zinc-200 disabled:opacity-40"
            aria-label="Fechar"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <form onSubmit={handleSubmit} className="space-y-4 p-5">
          {error && (
            <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
              {error}
            </div>
          )}

          <div>
            <label htmlFor="pr-title" className="mb-1 block text-xs font-medium text-zinc-300">
              Título do PR
            </label>
            <input
              id="pr-title"
              type="text"
              required
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              className="w-full rounded-lg border border-zinc-800 bg-zinc-900/90 px-3 py-2 text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
            />
          </div>

          <div>
            <label htmlFor="pr-body" className="mb-1 block text-xs font-medium text-zinc-300">
              Descrição
            </label>
            <textarea
              id="pr-body"
              rows={5}
              value={body}
              onChange={(e) => setBody(e.target.value)}
              className="w-full rounded-lg border border-zinc-800 bg-zinc-900/90 px-3 py-2 text-xs leading-relaxed text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
            />
          </div>

          <div className="flex items-center justify-end gap-2 pt-1">
            <button
              type="button"
              onClick={onClose}
              disabled={submitting}
              className="rounded-lg border border-zinc-800 px-3.5 py-1.5 text-xs font-medium text-zinc-300 hover:bg-zinc-900 disabled:opacity-40"
            >
              Cancelar
            </button>
            <button
              type="submit"
              disabled={submitting}
              className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-4 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
            >
              {submitting ? (
                <>
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  Publicando PR…
                </>
              ) : (
                <>
                  <GitPullRequest className="h-3.5 w-3.5" />
                  Push & Abrir PR
                </>
              )}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}
