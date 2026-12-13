import { useEffect, useRef, useState, type FormEvent } from 'react';
import { GitBranch, GitPullRequest } from 'lucide-react';
import type { CreatePRRequest, Session } from '../types/api';
import { sessionDisplayTitle } from '../lib/format';
import { Button, Dialog, Field, Input, Textarea } from './ui';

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
    const promptLine = current.prompt?.trim();
    setBody(
      promptLine
        ? `Automated changes from Open Litchi session.\n\n**Prompt:**\n${promptLine}`
        : 'Automated changes from Open Litchi session.',
    );
    setError(null);
  }, [open, sessionId]);

  if (!session) return null;

  const branchName = session.branch_name || `litchi/${session.id.slice(0, 8)}`;
  const targetBranch = session.default_branch || 'main';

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
      setError(err instanceof Error ? err.message : 'Failed to open pull request.');
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <Dialog
      open={open}
      onClose={() => {
        if (!submitting) onClose();
      }}
      closeOnBackdrop={!submitting}
      size="md"
      title="Open Pull Request"
      description={
        <span className="inline-flex items-center gap-1.5 font-mono text-[11.5px] text-ink-secondary">
          <GitBranch className="h-3.5 w-3.5 text-ink-muted" />
          <span>{branchName}</span>
          <span className="text-ink-muted">→</span>
          <span>{targetBranch}</span>
        </span>
      }
      footer={
        <>
          <Button variant="secondary" size="sm" onClick={onClose} disabled={submitting}>
            Cancel
          </Button>
          <Button
            type="submit"
            form="create-pr-form"
            variant="primary"
            size="sm"
            loading={submitting}
            icon={<GitPullRequest className="h-3.5 w-3.5" />}
          >
            {submitting ? 'Opening PR…' : 'Open Pull Request'}
          </Button>
        </>
      }
    >
      <form id="create-pr-form" onSubmit={handleSubmit} className="space-y-4">
        {error && (
          <div className="rounded-lg border border-status-danger/35 bg-status-danger-soft px-3 py-2 text-[12.5px] text-status-danger">
            {error}
          </div>
        )}

        <Field label="Title" htmlFor="pr-title" required>
          <Input
            id="pr-title"
            type="text"
            required
            value={title}
            onChange={(e) => setTitle(e.target.value)}
            placeholder="Summarize the changes"
          />
        </Field>

        <Field label="Description" htmlFor="pr-body">
          <Textarea
            id="pr-body"
            rows={5}
            value={body}
            onChange={(e) => setBody(e.target.value)}
            placeholder="Automated changes from Open Litchi session."
          />
        </Field>
      </form>
    </Dialog>
  );
}
