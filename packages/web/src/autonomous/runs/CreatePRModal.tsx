import { useEffect, useRef, useState, type FormEvent } from 'react';
import { GitBranch, GitPullRequest } from 'lucide-react';
import type { Environment } from '../../hub/types';
import { Button, Dialog, Field, Input, Select, Textarea } from '../../shared/components/ui';
import { runDisplayTitle } from '../format';
import type { AgentRun, CreatePRRequest } from '../types';

export interface CreatePRModalProps {
  open: boolean;
  run: AgentRun | null;
  environment?: Environment | null;
  onClose: () => void;
  onSubmit: (req: CreatePRRequest) => Promise<void>;
}

export function CreatePRModal({
  open,
  run,
  environment,
  onClose,
  onSubmit,
}: CreatePRModalProps) {
  const [repo, setRepo] = useState('');
  const [title, setTitle] = useState('');
  const [body, setBody] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const runId = run?.id ?? null;
  const runRef = useRef(run);
  runRef.current = run;
  const repos = environment?.repos ?? [];

  useEffect(() => {
    if (!open || !runId) return;
    const current = runRef.current;
    if (!current) return;
    setRepo(repos.find((r) => r.primary)?.name || repos[0]?.name || '');
    setTitle(runDisplayTitle(current));
    const promptLine = current.prompt?.trim();
    setBody(
      promptLine
        ? `Automated changes from Open Litchi autonomous run.\n\n**Prompt:**\n${promptLine}`
        : 'Automated changes from Open Litchi autonomous run.',
    );
    setError(null);
  }, [open, runId]);

  if (!run) return null;

  const activeRepo = repos.find((r) => r.name === repo) || repos[0];
  const branchName = activeRepo?.branch || run.branch_name || `litchi/${run.id.slice(0, 8)}`;

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setSubmitting(true);
    setError(null);
    try {
      await onSubmit({
        repo: repos.length > 1 && repo ? repo : undefined,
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

        {repos.length > 1 && (
          <Field label="Repository" htmlFor="pr-repo">
            <Select id="pr-repo" value={repo} onChange={(e) => setRepo(e.target.value)}>
              {repos.map((r) => (
                <option key={r.name} value={r.name}>
                  {r.name} ({r.branch})
                </option>
              ))}
            </Select>
          </Field>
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
            placeholder="Automated changes from Open Litchi autonomous run."
          />
        </Field>
      </form>
    </Dialog>
  );
}
