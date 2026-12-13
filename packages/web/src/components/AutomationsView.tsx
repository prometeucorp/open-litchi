import { useId, useMemo, useState, type FormEvent } from 'react';
import {
  Clock,
  FolderGit2,
  GitPullRequest,
  Github,
  Play,
  Plus,
  RefreshCw,
  Trash2,
  Webhook,
  Zap,
} from 'lucide-react';
import type {
  Automation,
  AutomationKind,
  CLIAdapter,
  CreateAutomationRequest,
  Project,
  RuntimeType,
  UpdateAutomationRequest,
} from '../types/api';
import { formatRelativeTime, parseAutomationConfig } from '../lib/format';
import {
  Badge,
  Button,
  CopyButton,
  Dialog,
  Disclosure,
  EmptyState,
  Field,
  Input,
  Select,
  Textarea,
} from './ui';

const CRON_PRESETS = [
  { label: 'Weekdays 09:00', expr: '0 9 * * 1-5' },
  { label: 'Mondays 09:00', expr: '0 9 * * 1' },
  { label: 'Daily 08:00', expr: '0 8 * * *' },
  { label: 'Every 6 hours', expr: '0 */6 * * *' },
];

const AGENT_OPTIONS: ReadonlyArray<{ id: CLIAdapter; label: string }> = [
  { id: 'claude-code', label: 'Claude Code' },
  { id: 'antigravity', label: 'Antigravity' },
  { id: 'codex', label: 'Codex' },
  { id: 'opencode', label: 'OpenCode' },
];

function formatAgentLabel(raw?: string): string {
  const lower = (raw || 'claude-code').trim().toLowerCase();
  if (lower === 'antigravity' || lower === 'agy') return 'Antigravity';
  if (lower === 'codex') return 'Codex';
  if (lower === 'opencode') return 'OpenCode';
  return 'Claude Code';
}

function triggerSummary(
  auto: Automation,
  cfg: Record<string, unknown>,
): { label: string; icon: typeof Clock; tone: 'info' | 'neutral' | 'paused' } {
  const schedule =
    typeof cfg.cron === 'string'
      ? cfg.cron
      : typeof cfg.schedule === 'string'
        ? cfg.schedule
        : '';

  switch (auto.kind) {
    case 'cron':
      return {
        label: schedule ? `Cron · ${schedule}` : 'Cron',
        icon: Clock,
        tone: 'info',
      };
    case 'github_issue':
      return {
        label: 'GitHub · Issue',
        icon: Github,
        tone: 'neutral',
      };
    case 'github_pr_comment':
      return {
        label: 'GitHub · Pull request',
        icon: GitPullRequest,
        tone: 'neutral',
      };
    case 'webhook':
    default:
      return {
        label: 'Webhook',
        icon: Webhook,
        tone: 'neutral',
      };
  }
}

export interface AutomationsViewProps {
  automations: Automation[];
  projects: Project[];
  nowMs: number;
  onRefresh: () => Promise<void>;
  onCreate: (req: CreateAutomationRequest) => Promise<Automation>;
  onUpdate: (id: string, req: UpdateAutomationRequest) => Promise<Automation>;
  onDelete: (id: string) => Promise<void>;
  onTrigger: (id: string) => Promise<void>;
}

export function AutomationsView({
  automations,
  projects,
  nowMs,
  onRefresh,
  onCreate,
  onUpdate,
  onDelete,
  onTrigger,
}: AutomationsViewProps) {
  const createFormId = useId();
  const [refreshing, setRefreshing] = useState(false);

  // New Automation dialog state (polling-safe local state)
  const [createOpen, setCreateOpen] = useState(false);
  const [name, setName] = useState('');
  const [projectId, setProjectId] = useState('');
  const [kind, setKind] = useState<AutomationKind>('cron');
  const [cronExpr, setCronExpr] = useState('0 9 * * 1-5');
  const [githubRepo, setGithubRepo] = useState('');
  const [githubLabel, setGithubLabel] = useState('litchi');
  const [prKeyword, setPrKeyword] = useState('');
  const [webhookSecret, setWebhookSecret] = useState('');
  const [promptTemplate, setPromptTemplate] = useState('');
  const [cliAdapter, setCliAdapter] = useState<CLIAdapter>('claude-code');
  const [runtimeType, setRuntimeType] = useState<RuntimeType>('vm');
  const [persistent, setPersistent] = useState(false);
  const [enabled, setEnabled] = useState(true);

  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const [listError, setListError] = useState<string | null>(null);
  const [busyId, setBusyId] = useState<string | null>(null);

  const projectMap = useMemo(() => new Map(projects.map((p) => [p.id, p])), [projects]);

  const origin = typeof window !== 'undefined' ? window.location.origin : '';
  const githubWebhookUrl = `${origin}/api/v1/webhooks/github`;

  const handleRefresh = async () => {
    setRefreshing(true);
    try {
      await onRefresh();
    } finally {
      setRefreshing(false);
    }
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!name.trim() || !promptTemplate.trim()) {
      setFormError('Enter both an automation name and a task prompt.');
      return;
    }

    const cfg: Record<string, unknown> = {};
    if (kind === 'cron') {
      if (!cronExpr.trim()) {
        setFormError('Enter a valid 5-field cron schedule.');
        return;
      }
      cfg.cron = cronExpr.trim();
      cfg.schedule = cronExpr.trim();
    } else if (kind === 'github_issue') {
      if (githubRepo.trim()) cfg.repo = githubRepo.trim();
      cfg.label = githubLabel.trim() || 'litchi';
    } else if (kind === 'github_pr_comment') {
      if (githubRepo.trim()) cfg.repo = githubRepo.trim();
      if (prKeyword.trim()) cfg.keyword = prKeyword.trim();
    } else if (kind === 'webhook') {
      if (webhookSecret.trim()) cfg.secret = webhookSecret.trim();
    }

    setSaving(true);
    setFormError(null);
    try {
      await onCreate({
        name: name.trim(),
        project_id: projectId || undefined,
        kind,
        config: cfg,
        prompt_template: promptTemplate.trim(),
        cli_adapter: cliAdapter,
        runtime_type: runtimeType,
        persistent,
        enabled,
      });
      setCreateOpen(false);
      setName('');
      setPromptTemplate('');
      setWebhookSecret('');
      setFormError(null);
    } catch (err) {
      setFormError(err instanceof Error ? err.message : 'Failed to create automation.');
    } finally {
      setSaving(false);
    }
  };

  const handleToggleEnabled = async (auto: Automation) => {
    setBusyId(auto.id);
    setListError(null);
    try {
      await onUpdate(auto.id, { enabled: !auto.enabled });
    } catch (err) {
      setListError(err instanceof Error ? err.message : 'Failed to update automation.');
    } finally {
      setBusyId(null);
    }
  };

  const handleTrigger = async (auto: Automation) => {
    setBusyId(auto.id);
    setListError(null);
    try {
      await onTrigger(auto.id);
    } catch (err) {
      setListError(err instanceof Error ? err.message : 'Failed to trigger automation.');
    } finally {
      setBusyId(null);
    }
  };

  const handleDelete = async (auto: Automation) => {
    setBusyId(auto.id);
    setListError(null);
    try {
      await onDelete(auto.id);
    } catch (err) {
      setListError(err instanceof Error ? err.message : 'Failed to delete automation.');
    } finally {
      setBusyId(null);
    }
  };

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas">
      {/* Page Header */}
      <header className="flex flex-wrap items-center justify-between gap-3 border-b border-line-subtle bg-canvas px-6 py-4">
        <div className="min-w-0">
          <h1 className="text-[16px] font-semibold tracking-tight text-ink">Automations</h1>
          <p className="mt-0.5 text-[12.5px] text-ink-secondary">
            Run autonomous sessions on a schedule or GitHub events.
          </p>
        </div>

        <div className="flex items-center gap-2">
          <Button
            variant="ghost"
            size="sm"
            iconOnly
            onClick={() => void handleRefresh()}
            disabled={refreshing}
            aria-label="Refresh automations"
            title="Refresh"
            icon={<RefreshCw className={`h-4 w-4 ${refreshing ? 'animate-spin' : ''}`} />}
          />
          <Button
            variant="primary"
            size="sm"
            icon={<Plus className="h-3.5 w-3.5" />}
            onClick={() => {
              setFormError(null);
              setCreateOpen(true);
            }}
          >
            New Automation
          </Button>
        </div>
      </header>

      {/* Main Content */}
      <div className="flex-1 overflow-y-auto px-6 py-5">
        <div className="mx-auto max-w-5xl space-y-5">
          {listError && (
            <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
              {listError}
            </div>
          )}

          {/* GitHub Webhook Setup (collapsed by default) */}
          <Disclosure
            title={
              <span className="inline-flex items-center gap-2">
                <Github className="h-3.5 w-3.5 text-ink-muted" />
                GitHub webhook setup
              </span>
            }
            summary="For issue & pull request triggers"
            variant="card"
            contentClassName="space-y-2.5"
          >
            <p className="text-[12px] text-ink-secondary">
              Add this payload URL in your GitHub repository webhook settings to trigger automations
              on issue labels or pull request comments.
            </p>
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-line bg-rail/60 px-3 py-2">
              <code className="min-w-0 truncate font-mono text-[12px] text-ink">
                {githubWebhookUrl}
              </code>
              <CopyButton value={githubWebhookUrl} label="Copy URL" variant="secondary" size="xs" />
            </div>
          </Disclosure>

          {/* Automations List */}
          {automations.length === 0 ? (
            <div className="rounded-xl border border-dashed border-line bg-surface/50">
              <EmptyState
                icon={<Zap className="h-5 w-5" />}
                title="No automations yet"
                description="Schedule recurring tasks with cron or trigger sessions automatically from GitHub issues, pull requests, and webhooks."
                action={
                  <Button
                    variant="primary"
                    size="md"
                    icon={<Plus className="h-4 w-4" />}
                    onClick={() => {
                      setFormError(null);
                      setCreateOpen(true);
                    }}
                  >
                    New Automation
                  </Button>
                }
              />
            </div>
          ) : (
            <div className="grid grid-cols-1 gap-3.5 lg:grid-cols-2">
              {automations.map((auto) => {
                const cfg = parseAutomationConfig(auto);
                const trigger = triggerSummary(auto, cfg);
                const TriggerIcon = trigger.icon;
                const proj = auto.project_id ? projectMap.get(auto.project_id) : undefined;
                const webhookUrl = `${origin}/api/v1/webhooks/${encodeURIComponent(auto.id)}`;
                const isBusy = busyId === auto.id;

                const repoText = typeof cfg.repo === 'string' ? cfg.repo : '';
                const labelText = typeof cfg.label === 'string' ? cfg.label : '';
                const keywordText = typeof cfg.keyword === 'string' ? cfg.keyword : '';

                const metaParts: string[] = [];
                if (proj) metaParts.push(proj.name);
                metaParts.push(formatAgentLabel(auto.cli_adapter));
                if (repoText) metaParts.push(repoText);
                if (labelText) metaParts.push(`label: ${labelText}`);
                if (keywordText) metaParts.push(`"${keywordText}"`);

                return (
                  <article
                    key={auto.id}
                    className={`flex flex-col justify-between rounded-xl border border-line bg-surface p-4 transition-opacity ${
                      auto.enabled ? '' : 'opacity-65'
                    }`}
                  >
                    <div className="space-y-3">
                      {/* Card Header */}
                      <div className="flex items-start justify-between gap-3">
                        <div className="min-w-0 space-y-1.5">
                          <h2 className="truncate text-[14px] font-semibold tracking-tight text-ink">
                            {auto.name}
                          </h2>
                          <div className="flex flex-wrap items-center gap-1.5">
                            <Badge tone={trigger.tone} size="sm" mono={auto.kind === 'cron'}>
                              <TriggerIcon className="h-3 w-3" />
                              {trigger.label}
                            </Badge>
                            {auto.persistent && (
                              <Badge tone="paused" size="sm">
                                Stay awake
                              </Badge>
                            )}
                          </div>
                        </div>

                        {/* Enable / Disable Toggle */}
                        <button
                          type="button"
                          role="switch"
                          aria-checked={auto.enabled}
                          aria-label={auto.enabled ? 'Disable automation' : 'Enable automation'}
                          disabled={isBusy}
                          onClick={() => void handleToggleEnabled(auto)}
                          className={`relative mt-0.5 inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 disabled:opacity-50 ${
                            auto.enabled ? 'bg-ink' : 'bg-elevated border border-line'
                          }`}
                        >
                          <span
                            className={`inline-block h-3.5 w-3.5 rounded-full transition-transform ${
                              auto.enabled
                                ? 'translate-x-5 bg-canvas'
                                : 'translate-x-0.5 bg-ink-muted'
                            }`}
                          />
                        </button>
                      </div>

                      {/* Project & Agent Summary Line */}
                      <div className="flex flex-wrap items-center gap-1.5 text-[12px] text-ink-secondary">
                        {proj && <FolderGit2 className="h-3.5 w-3.5 shrink-0 text-ink-muted" />}
                        <span className="truncate">{metaParts.join(' · ')}</span>
                      </div>

                      {/* Prompt Preview */}
                      <p className="line-clamp-2 rounded-lg border border-line-subtle bg-rail/50 px-3 py-2 text-[12.5px] leading-relaxed text-ink-secondary">
                        {auto.prompt_template}
                      </p>

                      {/* Generic Webhook Endpoint */}
                      {auto.kind === 'webhook' && (
                        <div className="flex items-center justify-between gap-2 rounded-lg border border-line-subtle bg-rail/50 px-2.5 py-1.5">
                          <code className="min-w-0 truncate font-mono text-[11px] text-ink-secondary">
                            POST {webhookUrl}
                          </code>
                          <CopyButton value={webhookUrl} size="xs" variant="ghost" />
                        </div>
                      )}
                    </div>

                    {/* Card Footer */}
                    <div className="mt-4 flex items-center justify-between gap-2 border-t border-line-subtle pt-3">
                      <span className="font-mono text-[11px] text-ink-muted tabular-nums">
                        Last run {formatRelativeTime(auto.last_run_at, nowMs)}
                      </span>

                      <div className="flex items-center gap-1.5">
                        <Button
                          variant="secondary"
                          size="xs"
                          loading={isBusy}
                          icon={<Play className="h-3 w-3" />}
                          onClick={() => void handleTrigger(auto)}
                        >
                          Run now
                        </Button>
                        <Button
                          variant="ghost"
                          size="xs"
                          iconOnly
                          disabled={isBusy}
                          onClick={() => void handleDelete(auto)}
                          aria-label="Delete automation"
                          title="Delete"
                          className="hover:text-status-danger"
                          icon={<Trash2 className="h-3.5 w-3.5" />}
                        />
                      </div>
                    </div>
                  </article>
                );
              })}
            </div>
          )}
        </div>
      </div>

      {/* New Automation Dialog */}
      <Dialog
        open={createOpen}
        onClose={() => {
          if (!saving) setCreateOpen(false);
        }}
        closeOnBackdrop={!saving}
        size="lg"
        title="New Automation"
        description="Trigger an autonomous session on a schedule, GitHub event, or webhook."
        footer={
          <>
            <Button
              variant="secondary"
              size="md"
              onClick={() => setCreateOpen(false)}
              disabled={saving}
            >
              Cancel
            </Button>
            <Button
              variant="primary"
              size="md"
              type="submit"
              form={createFormId}
              loading={saving}
              disabled={!name.trim() || !promptTemplate.trim()}
            >
              Create automation
            </Button>
          </>
        }
      >
        <form id={createFormId} onSubmit={handleSubmit} className="space-y-4">
          {formError && (
            <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
              {formError}
            </div>
          )}

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field label="Name" htmlFor="auto-name" required>
              <Input
                id="auto-name"
                type="text"
                required
                autoFocus
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="e.g. Weekly dependency updates"
              />
            </Field>

            <Field label="Project" htmlFor="auto-project">
              <Select
                id="auto-project"
                value={projectId}
                onChange={(e) => setProjectId(e.target.value)}
              >
                <option value="">No specific project</option>
                {projects.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name}
                  </option>
                ))}
              </Select>
            </Field>
          </div>

          <Field label="Trigger" htmlFor="auto-kind">
            <Select
              id="auto-kind"
              value={kind}
              onChange={(e) => setKind(e.target.value as AutomationKind)}
            >
              <option value="cron">Schedule (Cron)</option>
              <option value="github_issue">GitHub Issue (by label)</option>
              <option value="github_pr_comment">GitHub Pull Request (comment)</option>
              <option value="webhook">Custom Webhook</option>
            </Select>
          </Field>

          {/* Trigger-specific configuration */}
          <div className="rounded-lg border border-line-subtle bg-rail/50 p-3.5">
            {kind === 'cron' && (
              <div className="space-y-2.5">
                <Field
                  label="Cron schedule"
                  htmlFor="auto-cron"
                  labelRight={<span className="font-mono text-[11px]">min hour day month weekday</span>}
                >
                  <Input
                    id="auto-cron"
                    type="text"
                    mono
                    value={cronExpr}
                    onChange={(e) => setCronExpr(e.target.value)}
                    placeholder="0 9 * * 1-5"
                  />
                </Field>
                <div className="flex flex-wrap gap-1.5">
                  {CRON_PRESETS.map((preset) => (
                    <button
                      key={preset.expr}
                      type="button"
                      onClick={() => setCronExpr(preset.expr)}
                      className={`rounded-md border px-2 py-1 text-[11px] font-medium transition-colors cursor-pointer ${
                        cronExpr === preset.expr
                          ? 'border-line-strong bg-elevated text-ink'
                          : 'border-line bg-surface text-ink-secondary hover:text-ink'
                      }`}
                    >
                      {preset.label}
                    </button>
                  ))}
                </div>
              </div>
            )}

            {kind === 'github_issue' && (
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <Field label="Repository (optional)" htmlFor="auto-gh-repo">
                  <Input
                    id="auto-gh-repo"
                    type="text"
                    mono
                    value={githubRepo}
                    onChange={(e) => setGithubRepo(e.target.value)}
                    placeholder="owner/repo"
                  />
                </Field>
                <Field label="Trigger label" htmlFor="auto-gh-label">
                  <Input
                    id="auto-gh-label"
                    type="text"
                    mono
                    value={githubLabel}
                    onChange={(e) => setGithubLabel(e.target.value)}
                    placeholder="litchi"
                  />
                </Field>
              </div>
            )}

            {kind === 'github_pr_comment' && (
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <Field label="Repository (optional)" htmlFor="auto-pr-repo">
                  <Input
                    id="auto-pr-repo"
                    type="text"
                    mono
                    value={githubRepo}
                    onChange={(e) => setGithubRepo(e.target.value)}
                    placeholder="owner/repo"
                  />
                </Field>
                <Field label="Mention or keyword (optional)" htmlFor="auto-pr-keyword">
                  <Input
                    id="auto-pr-keyword"
                    type="text"
                    mono
                    value={prKeyword}
                    onChange={(e) => setPrKeyword(e.target.value)}
                    placeholder="@litchi"
                  />
                </Field>
              </div>
            )}

            {kind === 'webhook' && (
              <Field
                label="Signing secret (optional)"
                htmlFor="auto-webhook-secret"
                hint="Leave blank to accept unsigned POST requests."
              >
                <Input
                  id="auto-webhook-secret"
                  type="password"
                  mono
                  value={webhookSecret}
                  onChange={(e) => setWebhookSecret(e.target.value)}
                  placeholder="Optional shared secret"
                />
              </Field>
            )}
          </div>

          <Field label="Task prompt" htmlFor="auto-prompt" required>
            <Textarea
              id="auto-prompt"
              rows={3}
              required
              value={promptTemplate}
              onChange={(e) => setPromptTemplate(e.target.value)}
              placeholder="What should the agent do when this automation runs?"
            />
          </Field>

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field label="Agent" htmlFor="auto-agent">
              <Select
                id="auto-agent"
                value={cliAdapter}
                onChange={(e) => setCliAdapter(e.target.value as CLIAdapter)}
              >
                {AGENT_OPTIONS.map((a) => (
                  <option key={a.id} value={a.id}>
                    {a.label}
                  </option>
                ))}
              </Select>
            </Field>

            <Field label="Runtime" htmlFor="auto-runtime">
              <Select
                id="auto-runtime"
                value={runtimeType}
                onChange={(e) => setRuntimeType(e.target.value as RuntimeType)}
              >
                <option value="vm">VM</option>
                <option value="container">Container</option>
              </Select>
            </Field>
          </div>

          <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            <button
              type="button"
              role="switch"
              aria-checked={persistent}
              onClick={() => setPersistent((v) => !v)}
              className="flex items-center justify-between gap-3 rounded-lg border border-line bg-surface px-3 py-2.5 text-left transition-colors cursor-pointer hover:border-line-strong focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
            >
              <div className="min-w-0">
                <div className="text-[12.5px] font-medium text-ink">Keep machine awake</div>
                <div className="text-[11px] text-ink-muted">Skip automatic idle pause</div>
              </div>
              <span
                className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors ${
                  persistent ? 'bg-ink' : 'bg-elevated border border-line'
                }`}
              >
                <span
                  className={`inline-block h-3.5 w-3.5 rounded-full transition-transform ${
                    persistent ? 'translate-x-5 bg-canvas' : 'translate-x-0.5 bg-ink-muted'
                  }`}
                />
              </span>
            </button>

            <button
              type="button"
              role="switch"
              aria-checked={enabled}
              onClick={() => setEnabled((v) => !v)}
              className="flex items-center justify-between gap-3 rounded-lg border border-line bg-surface px-3 py-2.5 text-left transition-colors cursor-pointer hover:border-line-strong focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
            >
              <div className="min-w-0">
                <div className="text-[12.5px] font-medium text-ink">Enabled</div>
                <div className="text-[11px] text-ink-muted">Start listening immediately</div>
              </div>
              <span
                className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors ${
                  enabled ? 'bg-ink' : 'bg-elevated border border-line'
                }`}
              >
                <span
                  className={`inline-block h-3.5 w-3.5 rounded-full transition-transform ${
                    enabled ? 'translate-x-5 bg-canvas' : 'translate-x-0.5 bg-ink-muted'
                  }`}
                />
              </span>
            </button>
          </div>
        </form>
      </Dialog>
    </div>
  );
}
