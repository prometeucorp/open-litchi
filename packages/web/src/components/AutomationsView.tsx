import { useMemo, useState, type FormEvent } from 'react';
import {
  Check,
  Clock,
  Copy,
  GitPullRequest,
  Github,
  Infinity as InfinityIcon,
  Loader2,
  Play,
  Plus,
  RefreshCw,
  Trash2,
  Webhook,
  X,
  Zap,
} from 'lucide-react';
import type {
  Automation,
  AutomationKind,
  CreateAutomationRequest,
  Project,
  RuntimeType,
  UpdateAutomationRequest,
} from '../types/api';
import { formatRelativeTime, parseAutomationConfig } from '../lib/format';

const CRON_PRESETS = [
  { label: 'Segunda 09:00', expr: '0 9 * * 1' },
  { label: 'Diário 08:00', expr: '0 8 * * *' },
  { label: 'A cada 6h', expr: '0 */6 * * *' },
  { label: 'A cada hora', expr: '0 * * * *' },
];

interface AutomationsViewProps {
  automations: Automation[];
  projects: Project[];
  nowMs: number;
  onRefresh: () => Promise<void>;
  onCreate: (req: CreateAutomationRequest) => Promise<Automation>;
  onUpdate: (id: string, req: UpdateAutomationRequest) => Promise<Automation>;
  onDelete: (id: string) => Promise<void>;
  onTrigger: (id: string) => Promise<void>;
}

function kindMeta(kind: AutomationKind): {
  label: string;
  badge: string;
  icon: typeof Clock;
} {
  switch (kind) {
    case 'cron':
      return {
        label: 'Cron Agendado',
        badge: 'border-sky-500/35 bg-sky-500/12 text-sky-300',
        icon: Clock,
      };
    case 'github_issue':
      return {
        label: 'GitHub Issue',
        badge: 'border-violet-500/35 bg-violet-500/12 text-violet-300',
        icon: Github,
      };
    case 'github_pr_comment':
      return {
        label: 'GitHub PR Comment',
        badge: 'border-emerald-500/35 bg-emerald-500/12 text-emerald-300',
        icon: GitPullRequest,
      };
    case 'webhook':
    default:
      return {
        label: 'Webhook',
        badge: 'border-amber-500/35 bg-amber-500/12 text-amber-300',
        icon: Webhook,
      };
  }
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
  const [creating, setCreating] = useState(false);
  const [name, setName] = useState('');
  const [projectId, setProjectId] = useState('');
  const [kind, setKind] = useState<AutomationKind>('cron');
  const [cronExpr, setCronExpr] = useState('0 9 * * 1');
  const [githubRepo, setGithubRepo] = useState('');
  const [githubLabel, setGithubLabel] = useState('litchi');
  const [prKeyword, setPrKeyword] = useState('');
  const [webhookSecret, setWebhookSecret] = useState('');
  const [promptTemplate, setPromptTemplate] = useState('');
  const [cliAdapter, setCliAdapter] = useState('claude-code');
  const [runtimeType, setRuntimeType] = useState<RuntimeType>('vm');
  const [persistent, setPersistent] = useState(false);
  const [enabled, setEnabled] = useState(true);

  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [copiedKey, setCopiedKey] = useState<string | null>(null);

  const projectMap = useMemo(() => new Map(projects.map((p) => [p.id, p])), [projects]);

  const origin = typeof window !== 'undefined' ? window.location.origin : '';
  const githubWebhookUrl = `${origin}/api/v1/webhooks/github`;

  const copyText = (key: string, text: string) => {
    void navigator.clipboard.writeText(text);
    setCopiedKey(key);
    window.setTimeout(() => setCopiedKey(null), 1800);
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!name.trim() || !promptTemplate.trim()) {
      setError('Informe o nome da automação e o template de prompt.');
      return;
    }

    const cfg: Record<string, unknown> = {};
    if (kind === 'cron') {
      if (!cronExpr.trim()) {
        setError('Informe a expressão cron (5 campos).');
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
    setError(null);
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
      setCreating(false);
      setName('');
      setPromptTemplate('');
      setWebhookSecret('');
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Falha ao criar automação');
    } finally {
      setSaving(false);
    }
  };

  const handleToggleEnabled = async (auto: Automation) => {
    setBusyId(auto.id);
    setError(null);
    try {
      await onUpdate(auto.id, { enabled: !auto.enabled });
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Falha ao atualizar automação');
    } finally {
      setBusyId(null);
    }
  };

  const handleTrigger = async (auto: Automation) => {
    setBusyId(auto.id);
    setError(null);
    try {
      await onTrigger(auto.id);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Falha ao disparar automação');
    } finally {
      setBusyId(null);
    }
  };

  const handleDelete = async (auto: Automation) => {
    setBusyId(auto.id);
    setError(null);
    try {
      await onDelete(auto.id);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Falha ao remover automação');
    } finally {
      setBusyId(null);
    }
  };

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-zinc-950">
      {/* Top Bar */}
      <header className="flex flex-wrap items-center justify-between gap-3 border-b border-zinc-800/80 bg-[#0b0c0f] px-5 py-3.5">
        <div className="flex items-center gap-3">
          <div className="flex h-9 w-9 items-center justify-center rounded-lg border border-zinc-800 bg-zinc-900 text-emerald-400">
            <Zap className="h-4.5 w-4.5" />
          </div>
          <div>
            <h2 className="text-sm font-semibold text-zinc-100">Automações & Gatilhos</h2>
            <p className="text-xs text-zinc-400">
              Cron agendado, Issues/PRs do GitHub e Webhooks genéricos com suporte a VMs persistentes
            </p>
          </div>
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => void onRefresh()}
            className="inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs font-medium text-zinc-300 transition hover:border-zinc-700 hover:text-zinc-100"
          >
            <RefreshCw className="h-3.5 w-3.5" />
            Atualizar
          </button>
          <button
            type="button"
            onClick={() => setCreating((v) => !v)}
            className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400"
          >
            {creating ? <X className="h-3.5 w-3.5" /> : <Plus className="h-3.5 w-3.5 stroke-[2.5]" />}
            {creating ? 'Cancelar' : 'Nova Automação'}
          </button>
        </div>
      </header>

      <div className="flex-1 overflow-y-auto p-5 space-y-5">
        {error && (
          <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-200">
            {error}
          </div>
        )}

        {/* GitHub Global Webhook Endpoint Banner */}
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-zinc-800 bg-[#0d0e12] px-4 py-3">
          <div className="flex items-center gap-2.5 min-w-0">
            <Github className="h-4 w-4 shrink-0 text-zinc-300" />
            <div className="min-w-0">
              <div className="text-xs font-medium text-zinc-200">Endpoint de Webhook do GitHub</div>
              <div className="truncate font-mono text-[11px] text-emerald-400">
                {githubWebhookUrl}
              </div>
            </div>
          </div>
          <button
            type="button"
            onClick={() => copyText('github-hook', githubWebhookUrl)}
            className="inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 text-xs font-medium text-zinc-200 transition hover:border-zinc-700"
          >
            {copiedKey === 'github-hook' ? (
              <>
                <Check className="h-3.5 w-3.5 text-emerald-400" />
                Copiado
              </>
            ) : (
              <>
                <Copy className="h-3.5 w-3.5" />
                Copiar URL
              </>
            )}
          </button>
        </div>

        {/* Create Automation Form */}
        {creating && (
          <form
            onSubmit={handleSubmit}
            className="rounded-xl border border-emerald-500/35 bg-[#0d0f14] p-4 space-y-4"
          >
            <h3 className="text-xs font-semibold text-emerald-300">Configurar Nova Automação</h3>

            <div className="grid grid-cols-1 gap-3 md:grid-cols-3">
              <div>
                <label className="mb-1 block text-[11px] font-medium text-zinc-400">Nome *</label>
                <input
                  type="text"
                  required
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  placeholder="Ex: Atualizar deps toda segunda"
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                />
              </div>

              <div>
                <label className="mb-1 block text-[11px] font-medium text-zinc-400">Tipo de Gatilho</label>
                <select
                  value={kind}
                  onChange={(e) => setKind(e.target.value as AutomationKind)}
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
                >
                  <option value="cron">Cron Agendado</option>
                  <option value="github_issue">GitHub Issue (label)</option>
                  <option value="github_pr_comment">GitHub PR Comment</option>
                  <option value="webhook">Webhook Genérico</option>
                </select>
              </div>

              <div>
                <label className="mb-1 block text-[11px] font-medium text-zinc-400">Projeto</label>
                <select
                  value={projectId}
                  onChange={(e) => setProjectId(e.target.value)}
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
                >
                  <option value="">Sem projeto específico</option>
                  {projects.map((p) => (
                    <option key={p.id} value={p.id}>
                      {p.name}
                    </option>
                  ))}
                </select>
              </div>
            </div>

            {/* Kind-specific config */}
            <div className="rounded-lg border border-zinc-800/80 bg-zinc-950/70 p-3 space-y-2.5">
              {kind === 'cron' && (
                <>
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <label className="text-[11px] font-medium text-zinc-300">
                      Expressão Cron (5 campos: min hora dia mês sem)
                    </label>
                    <div className="flex flex-wrap gap-1.5">
                      {CRON_PRESETS.map((p) => (
                        <button
                          key={p.expr}
                          type="button"
                          onClick={() => setCronExpr(p.expr)}
                          className="rounded border border-zinc-800 bg-zinc-900 px-2 py-0.5 text-[10px] text-zinc-300 hover:border-emerald-500/40 hover:text-emerald-300"
                        >
                          {p.label}
                        </button>
                      ))}
                    </div>
                  </div>
                  <input
                    type="text"
                    value={cronExpr}
                    onChange={(e) => setCronExpr(e.target.value)}
                    placeholder="0 9 * * 1"
                    className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
                  />
                </>
              )}

              {kind === 'github_issue' && (
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <div>
                    <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                      Repositório (owner/repo, opcional)
                    </label>
                    <input
                      type="text"
                      value={githubRepo}
                      onChange={(e) => setGithubRepo(e.target.value)}
                      placeholder="ex: org/example-backend"
                      className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                    />
                  </div>
                  <div>
                    <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                      Label disparadora
                    </label>
                    <input
                      type="text"
                      value={githubLabel}
                      onChange={(e) => setGithubLabel(e.target.value)}
                      placeholder="litchi"
                      className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
                    />
                  </div>
                </div>
              )}

              {kind === 'github_pr_comment' && (
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <div>
                    <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                      Repositório (owner/repo, opcional)
                    </label>
                    <input
                      type="text"
                      value={githubRepo}
                      onChange={(e) => setGithubRepo(e.target.value)}
                      placeholder="ex: org/example-backend"
                      className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                    />
                  </div>
                  <div>
                    <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                      Filtro de menção/keyword (opcional)
                    </label>
                    <input
                      type="text"
                      value={prKeyword}
                      onChange={(e) => setPrKeyword(e.target.value)}
                      placeholder="ex: @litchi"
                      className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                    />
                  </div>
                </div>
              )}

              {kind === 'webhook' && (
                <div>
                  <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                    HMAC-SHA256 Secret (opcional — header <code className="font-mono">X-Litchi-Signature-256</code>)
                  </label>
                  <input
                    type="password"
                    value={webhookSecret}
                    onChange={(e) => setWebhookSecret(e.target.value)}
                    placeholder="Deixe vazio para aceitar sem assinatura HMAC"
                    className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                  />
                </div>
              )}
            </div>

            {/* Prompt Template */}
            <div>
              <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                Template de Prompt *
              </label>
              <textarea
                rows={3}
                required
                value={promptTemplate}
                onChange={(e) => setPromptTemplate(e.target.value)}
                placeholder="Ex: Atualize dependências, rode npm test + smoke test no browser e abra PR se tudo passar."
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
              />
            </div>

            {/* Runtime / CLI / Flags */}
            <div className="flex flex-wrap items-center justify-between gap-4">
              <div className="flex flex-wrap items-center gap-3">
                <select
                  value={cliAdapter}
                  onChange={(e) => setCliAdapter(e.target.value)}
                  className="rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-200 focus:border-emerald-500/60 focus:outline-none"
                >
                  <option value="claude-code">claude-code</option>
                  <option value="codex">codex</option>
                  <option value="opencode">opencode</option>
                  <option value="antigravity">antigravity (agy)</option>
                </select>
                <select
                  value={runtimeType}
                  onChange={(e) => setRuntimeType(e.target.value as RuntimeType)}
                  className="rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-200 focus:border-emerald-500/60 focus:outline-none"
                >
                  <option value="vm">VM (KVM)</option>
                  <option value="container">Container</option>
                </select>

                <label className="inline-flex cursor-pointer items-center gap-2 text-xs text-zinc-300">
                  <input
                    type="checkbox"
                    checked={persistent}
                    onChange={(e) => setPersistent(e.target.checked)}
                    className="h-3.5 w-3.5 rounded border-zinc-700 bg-zinc-900 accent-emerald-500"
                  />
                  <InfinityIcon className="h-3.5 w-3.5 text-violet-400" />
                  Ambiente Persistente
                </label>

                <label className="inline-flex cursor-pointer items-center gap-2 text-xs text-zinc-300">
                  <input
                    type="checkbox"
                    checked={enabled}
                    onChange={(e) => setEnabled(e.target.checked)}
                    className="h-3.5 w-3.5 rounded border-zinc-700 bg-zinc-900 accent-emerald-500"
                  />
                  Ativa
                </label>
              </div>

              <div className="flex items-center gap-2">
                <button
                  type="button"
                  onClick={() => setCreating(false)}
                  className="rounded-lg border border-zinc-800 px-3 py-1.5 text-xs font-medium text-zinc-300 hover:bg-zinc-900"
                >
                  Cancelar
                </button>
                <button
                  type="submit"
                  disabled={saving}
                  className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-4 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
                >
                  {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                  Criar Automação
                </button>
              </div>
            </div>
          </form>
        )}

        {/* Automations List */}
        {automations.length === 0 ? (
          <div className="flex flex-col items-center justify-center rounded-xl border border-dashed border-zinc-800 bg-[#0c0d10] px-6 py-14 text-center">
            <Zap className="h-10 w-10 text-zinc-600" />
            <h3 className="mt-3 text-sm font-semibold text-zinc-200">
              Nenhuma automação configurada
            </h3>
            <p className="mt-1 max-w-md text-xs text-zinc-400">
              Crie rotinas Cron, gatilhos por label de Issue/PR no GitHub ou endpoints Webhook para disparar agentes automaticamente.
            </p>
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-3.5 xl:grid-cols-2">
            {automations.map((auto) => {
              const meta = kindMeta(auto.kind);
              const KindIcon = meta.icon;
              const cfg = parseAutomationConfig(auto);
              const proj = auto.project_id ? projectMap.get(auto.project_id) : undefined;
              const webhookUrl = `${origin}/api/v1/webhooks/${encodeURIComponent(auto.id)}`;
              const isBusy = busyId === auto.id;

              const scheduleText =
                typeof cfg.cron === 'string'
                  ? cfg.cron
                  : typeof cfg.schedule === 'string'
                    ? cfg.schedule
                    : '';
              const labelText = typeof cfg.label === 'string' ? cfg.label : '';
              const repoText = typeof cfg.repo === 'string' ? cfg.repo : '';

              return (
                <div
                  key={auto.id}
                  className={`flex flex-col justify-between rounded-xl border p-4 transition ${
                    auto.enabled
                      ? 'border-zinc-800 bg-[#0d0e12]'
                      : 'border-zinc-800/60 bg-zinc-950/60 opacity-75'
                  }`}
                >
                  <div>
                    <div className="flex items-start justify-between gap-3">
                      <div className="min-w-0">
                        <div className="flex flex-wrap items-center gap-2">
                          <h3 className="truncate text-sm font-semibold text-zinc-100">
                            {auto.name}
                          </h3>
                          <span
                            className={`inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10px] font-medium ${meta.badge}`}
                          >
                            <KindIcon className="h-3 w-3" />
                            {meta.label}
                          </span>
                          {auto.persistent && (
                            <span className="inline-flex items-center gap-1 rounded-full border border-violet-500/35 bg-violet-500/12 px-2 py-0.5 text-[10px] font-medium text-violet-300">
                              <InfinityIcon className="h-3 w-3" />
                              Persistente
                            </span>
                          )}
                        </div>

                        <div className="mt-1.5 flex flex-wrap items-center gap-2 font-mono text-[10.5px] text-zinc-500">
                          {proj && <span className="text-zinc-300">{proj.name}</span>}
                          {scheduleText && (
                            <span className="rounded bg-zinc-900 px-1.5 py-0.5 text-sky-300">
                              {scheduleText}
                            </span>
                          )}
                          {repoText && <span>{repoText}</span>}
                          {labelText && (
                            <span className="rounded bg-zinc-900 px-1.5 py-0.5 text-violet-300">
                              label:{labelText}
                            </span>
                          )}
                          <span>{auto.cli_adapter || 'claude-code'}</span>
                        </div>
                      </div>

                      {/* Enabled toggle switch */}
                      <button
                        type="button"
                        onClick={() => void handleToggleEnabled(auto)}
                        disabled={isBusy}
                        aria-label={auto.enabled ? 'Desativar automação' : 'Ativar automação'}
                        className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full border transition ${
                          auto.enabled
                            ? 'border-emerald-400/50 bg-emerald-500/30'
                            : 'border-zinc-700 bg-zinc-900'
                        }`}
                      >
                        <span
                          className={`inline-block h-3.5 w-3.5 rounded-full transition-transform ${
                            auto.enabled
                              ? 'translate-x-4 bg-emerald-400'
                              : 'translate-x-0.5 bg-zinc-500'
                          }`}
                        />
                      </button>
                    </div>

                    <p className="mt-3 line-clamp-2 rounded-lg border border-zinc-800/70 bg-zinc-950/70 px-3 py-2 text-xs text-zinc-300">
                      {auto.prompt_template}
                    </p>

                    {auto.kind === 'webhook' && (
                      <div className="mt-2.5 flex items-center justify-between gap-2 rounded-lg border border-zinc-800/80 bg-zinc-950 px-2.5 py-1.5">
                        <code className="truncate font-mono text-[10.5px] text-amber-300/90">
                          POST {webhookUrl}
                        </code>
                        <button
                          type="button"
                          onClick={() => copyText(auto.id, webhookUrl)}
                          className="inline-flex shrink-0 items-center gap-1 rounded px-1.5 py-0.5 text-[10px] text-zinc-400 hover:bg-zinc-900 hover:text-zinc-200"
                        >
                          {copiedKey === auto.id ? (
                            <Check className="h-3 w-3 text-emerald-400" />
                          ) : (
                            <Copy className="h-3 w-3" />
                          )}
                          Copiar
                        </button>
                      </div>
                    )}
                  </div>

                  <div className="mt-4 flex items-center justify-between gap-2 border-t border-zinc-800/70 pt-3">
                    <span className="font-mono text-[10.5px] text-zinc-500">
                      Última execução: {formatRelativeTime(auto.last_run_at, nowMs)}
                    </span>

                    <div className="flex items-center gap-1.5">
                      <button
                        type="button"
                        onClick={() => void handleTrigger(auto)}
                        disabled={isBusy}
                        className="inline-flex items-center gap-1 rounded-md border border-emerald-500/35 bg-emerald-500/12 px-2.5 py-1 text-[11px] font-semibold text-emerald-300 transition hover:bg-emerald-500/20 disabled:opacity-50"
                      >
                        {isBusy ? (
                          <Loader2 className="h-3 w-3 animate-spin" />
                        ) : (
                          <Play className="h-3 w-3 fill-current" />
                        )}
                        Executar
                      </button>
                      <button
                        type="button"
                        onClick={() => void handleDelete(auto)}
                        disabled={isBusy}
                        className="inline-flex items-center gap-1 rounded-md border border-zinc-800 bg-zinc-900 px-2 py-1 text-[11px] text-zinc-400 transition hover:border-rose-500/40 hover:text-rose-300 disabled:opacity-50"
                        aria-label="Excluir automação"
                      >
                        <Trash2 className="h-3 w-3" />
                      </button>
                    </div>
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
}
