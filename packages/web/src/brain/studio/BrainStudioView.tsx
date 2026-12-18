import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  KeyRound,
  Loader2,
  Play,
  Plus,
  RefreshCw,
  Save,
  Trash2,
  Zap,
} from 'lucide-react';
import { Badge, Button, EmptyState, StatusDot } from '../../shared/components/ui';
import { brainApi } from '../api';
import { BrainTopBar } from '../components/BrainTopBar';
import { formatRelativeAgo } from '../format';
import type {
  AgentSpec,
  BrainConfig,
  CalibrationCase,
  ContextDoc,
  HarnessStatus,
} from '../types';
import { serializeAgentToYaml } from '../yaml';

export type StudioSubTab = 'context' | 'agents' | 'cases';

const CORE_CONTEXT_FILES = new Set([
  'identity.md',
  'okrs.md',
  'team.md',
  'voice.md',
  'calibration_rules.md',
  'learned_memory.md',
]);

const CONTEXT_DESCRIPTIONS: Record<string, string> = {
  'identity.md': 'Identidade, papel, sistemas e escopo operacional',
  'okrs.md': 'OKRs ativos e regras de trade-off de escopo',
  'team.md': 'Topologia do time, donos de serviço e delegação',
  'voice.md': 'Estilo real de escrita no Slack (usado no System 2)',
  'calibration_rules.md': 'Regras aprendidas via rejeições/calibrações do Oversee',
  'learned_memory.md': 'Fatos e decisões extraídos das threads aprovadas',
};

const HARNESS_LABELS: Record<string, string> = {
  claude: 'claude — Claude Code CLI (BYO Subscription / OAuth)',
  codex: 'codex — OpenAI Codex CLI (ChatGPT Pro/Plus auth.json)',
  agy: 'agy — Google Antigravity CLI (OAuth / Gemini)',
  anthropic_api: 'anthropic_api — Direct Anthropic HTTP API',
  openai_api: 'openai_api — Direct OpenAI HTTP API',
  gemini_api: 'gemini_api — Direct Gemini HTTP API',
};

export interface BrainStudioViewProps {
  config: BrainConfig | null;
  liveEnabled: boolean;
  togglingLive: boolean;
  wsConnected: boolean;
  initialTab?: string;
  nowMs: number;
  onToggleLive: (next: boolean) => void;
  onRefreshConfig: () => Promise<void>;
  onUpdateJevBaseUrl: (nextUrl: string) => Promise<void>;
  onTabChange?: (tab: StudioSubTab) => void;
  onRetestCaseInCanvas: (calibrationCase: CalibrationCase) => void;
  onOpenCredentialsSettings?: () => void;
}

export function BrainStudioView({
  config,
  liveEnabled,
  togglingLive,
  wsConnected,
  initialTab,
  nowMs,
  onToggleLive,
  onRefreshConfig,
  onUpdateJevBaseUrl,
  onTabChange,
  onRetestCaseInCanvas,
  onOpenCredentialsSettings,
}: BrainStudioViewProps) {
  const resolvedTab: StudioSubTab =
    initialTab === 'agents' || initialTab === 'cases' ? initialTab : 'context';
  const [activeTab, setActiveTab] = useState<StudioSubTab>(resolvedTab);

  useEffect(() => {
    if (initialTab === 'context' || initialTab === 'agents' || initialTab === 'cases') {
      setActiveTab(initialTab);
    }
  }, [initialTab]);

  const [docs, setDocs] = useState<ContextDoc[]>([]);
  const [agents, setAgents] = useState<AgentSpec[]>([]);
  const [cases, setCases] = useState<CalibrationCase[]>([]);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);

  // Context Docs state
  const [selectedFilename, setSelectedFilename] = useState<string>('');
  const [docContentDraft, setDocContentDraft] = useState<string>('');
  const [docDirty, setDocDirty] = useState(false);
  const [savingDoc, setSavingDoc] = useState(false);
  const [newDocName, setNewDocName] = useState('');
  const [creatingDoc, setCreatingDoc] = useState(false);

  // CLI Agents state
  const [selectedAgentId, setSelectedAgentId] = useState<string>('');
  const [agentDraft, setAgentDraft] = useState<AgentSpec | null>(null);
  const [agentYamlMode, setAgentYamlMode] = useState(false);
  const [agentYamlDraft, setAgentYamlDraft] = useState('');
  const [agentDirty, setAgentDirty] = useState(false);
  const [savingAgent, setSavingAgent] = useState(false);
  const [jevUrlDraft, setJevUrlDraft] = useState(config?.jev_base_url || 'https://api.typesafe.ai');
  const [savingJevUrl, setSavingJevUrl] = useState(false);

  // Toast feedback
  const [toast, setToast] = useState<{
    message: string;
    tone: 'info' | 'success' | 'danger';
  } | null>(null);

  useEffect(() => {
    if (config?.jev_base_url) {
      setJevUrlDraft(config.jev_base_url);
    }
  }, [config?.jev_base_url]);

  useEffect(() => {
    if (!toast) return;
    const t = window.setTimeout(() => setToast(null), 3500);
    return () => window.clearTimeout(t);
  }, [toast]);

  const showNotice = useCallback(
    (message: string, tone: 'info' | 'success' | 'danger' = 'info') => {
      setToast({ message, tone });
    },
    [],
  );

  const loadAll = useCallback(
    async (isManual = false) => {
      if (isManual) setRefreshing(true);
      else setLoading(true);
      try {
        const [dList, aList, cList] = await Promise.all([
          brainApi.listContextDocs(),
          brainApi.listAgents(),
          brainApi.listCalibrationCases(),
          isManual ? onRefreshConfig() : Promise.resolve(),
        ]);
        setDocs(dList);
        setAgents(aList);
        setCases(cList);

        setSelectedFilename((prev) => {
          const target =
            (prev && dList.find((d) => d.filename === prev)) || dList[0] || null;
          if (target) {
            setDocContentDraft(target.content);
            setDocDirty(false);
            return target.filename;
          }
          return '';
        });

        setSelectedAgentId((prev) => {
          const target = (prev && aList.find((a) => a.id === prev)) || aList[0] || null;
          if (target) {
            setAgentDraft({ ...target });
            setAgentYamlDraft(target.raw_yaml || serializeAgentToYaml(target));
            setAgentDirty(false);
            return target.id;
          }
          return '';
        });
      } catch (err) {
        showNotice(
          err instanceof Error ? err.message : 'Falha ao carregar arquivos de --brain-dir.',
          'danger',
        );
      } finally {
        setLoading(false);
        setRefreshing(false);
      }
    },
    [onRefreshConfig, showNotice],
  );

  useEffect(() => {
    void loadAll(false);
  }, []); // eslint-disable-line react-hooks/exhaustive-deps

  const handleSwitchTab = (tab: StudioSubTab) => {
    setActiveTab(tab);
    onTabChange?.(tab);
  };

  const activeDoc = useMemo(
    () => docs.find((d) => d.filename === selectedFilename) ?? docs[0] ?? null,
    [docs, selectedFilename],
  );

  const handleSelectDoc = (doc: ContextDoc) => {
    setSelectedFilename(doc.filename);
    setDocContentDraft(doc.content);
    setDocDirty(false);
  };

  const handleSaveDoc = useCallback(async () => {
    if (!activeDoc) return;
    setSavingDoc(true);
    try {
      const saved = await brainApi.putContextDoc(activeDoc.filename, {
        content: docContentDraft,
        title: activeDoc.title,
      });
      setDocs((prev) =>
        prev.map((d) =>
          d.filename === activeDoc.filename
            ? {
                ...d,
                ...saved,
                filename: saved.filename || activeDoc.filename,
                content: saved.content ?? docContentDraft,
              }
            : d,
        ),
      );
      setDocDirty(false);
      showNotice(`Salvo em context/${activeDoc.filename}`, 'success');
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao salvar documento Markdown.',
        'danger',
      );
    } finally {
      setSavingDoc(false);
    }
  }, [activeDoc, docContentDraft, showNotice]);

  const handleCreateDoc = async () => {
    const clean = newDocName
      .trim()
      .toLowerCase()
      .replace(/[^a-z0-9._-]/g, '-');
    if (!clean) return;
    const filename = clean.endsWith('.md') ? clean : `${clean}.md`;
    setSavingDoc(true);
    try {
      const initialContent = `# ${filename.replace(/\.md$/, '')}\n\n`;
      const saved = await brainApi.putContextDoc(filename, {
        content: initialContent,
      });
      const created: ContextDoc = {
        filename: saved.filename || filename,
        title: saved.title || filename,
        content: saved.content ?? initialContent,
        updated_at: saved.updated_at || new Date().toISOString(),
      };
      setDocs((prev) => [...prev.filter((d) => d.filename !== created.filename), created]);
      setSelectedFilename(created.filename);
      setDocContentDraft(created.content);
      setDocDirty(false);
      setNewDocName('');
      setCreatingDoc(false);
      showNotice(`Arquivo context/${created.filename} criado!`, 'success');
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao criar documento.',
        'danger',
      );
    } finally {
      setSavingDoc(false);
    }
  };

  const handleDeleteDoc = async (doc: ContextDoc) => {
    if (CORE_CONTEXT_FILES.has(doc.filename)) return;
    try {
      await brainApi.deleteContextDoc(doc.filename);
      const remaining = docs.filter((d) => d.filename !== doc.filename);
      setDocs(remaining);
      if (selectedFilename === doc.filename && remaining[0]) {
        handleSelectDoc(remaining[0]);
      }
      showNotice(`Arquivo context/${doc.filename} removido.`, 'info');
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao excluir documento.',
        'danger',
      );
    }
  };

  const handleSelectAgent = (ag: AgentSpec) => {
    setSelectedAgentId(ag.id);
    setAgentDraft({ ...ag, context_files: [...(ag.context_files || [])] });
    setAgentYamlDraft(ag.raw_yaml || serializeAgentToYaml(ag));
    setAgentDirty(false);
  };

  const updateAgentField = (patch: Partial<AgentSpec>) => {
    if (!agentDraft) return;
    const next = { ...agentDraft, ...patch };
    setAgentDraft(next);
    setAgentYamlDraft(serializeAgentToYaml(next));
    setAgentDirty(true);
  };

  const handleSaveAgent = async () => {
    if (!agentDraft) return;
    setSavingAgent(true);
    try {
      const body = agentYamlMode
        ? { raw_yaml: agentYamlDraft }
        : { agent: { ...agentDraft, raw_yaml: undefined } };
      const saved = await brainApi.putAgent(agentDraft.id, body);
      setAgents((prev) => {
        const exists = prev.some((a) => a.id === saved.id || a.id === agentDraft.id);
        return exists
          ? prev.map((a) => (a.id === agentDraft.id || a.id === saved.id ? saved : a))
          : [...prev, saved];
      });
      setSelectedAgentId(saved.id);
      setAgentDraft({ ...saved });
      setAgentYamlDraft(saved.raw_yaml || serializeAgentToYaml(saved));
      setAgentDirty(false);
      setAgentYamlMode(false);
      showNotice(`Salvo em agents/${saved.id}.yaml`, 'success');
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao salvar agente CLI.',
        'danger',
      );
    } finally {
      setSavingAgent(false);
    }
  };

  const handleCreateAgent = async () => {
    const newId = `custom-agent-${agents.length + 1}`;
    const starter: AgentSpec = {
      id: newId,
      name: 'Custom Local CLI Agent',
      harness: 'claude',
      model: '',
      workdir: '',
      max_turns: 6,
      timeout_sec: 120,
      context_files: ['identity.md', 'okrs.md', 'calibration_rules.md'],
      system_prompt:
        'Analise a thread hidratada do Slack e retorne ActionItems cirúrgicos em JSON válido.',
    };
    try {
      const saved = await brainApi.putAgent(newId, { agent: starter });
      setAgents((prev) => [...prev, saved]);
      handleSelectAgent(saved);
      showNotice(`Agente '${saved.id}' criado e disponível nos blocos Agent CLI!`, 'success');
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao criar novo agente.',
        'danger',
      );
    }
  };

  const handleDeleteAgent = async (ag: AgentSpec) => {
    if (agents.length <= 1) return;
    try {
      await brainApi.deleteAgent(ag.id);
      const remaining = agents.filter((a) => a.id !== ag.id);
      setAgents(remaining);
      if (selectedAgentId === ag.id && remaining[0]) {
        handleSelectAgent(remaining[0]);
      }
      showNotice(`Agente '${ag.id}' removido.`, 'info');
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao remover agente.',
        'danger',
      );
    }
  };

  const handleDeleteCalibrationCase = async (caseId: string) => {
    try {
      await brainApi.deleteCalibrationCase(caseId);
      setCases((prev) => prev.filter((c) => c.id !== caseId));
      showNotice('Calibration case removido.', 'info');
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao remover caso de calibração.',
        'danger',
      );
    }
  };

  const handleSaveJevUrl = async () => {
    const clean = jevUrlDraft.trim();
    if (!clean) return;
    setSavingJevUrl(true);
    try {
      await onUpdateJevBaseUrl(clean);
      showNotice('Jev base URL atualizado.', 'success');
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao atualizar Jev URL.',
        'danger',
      );
    } finally {
      setSavingJevUrl(false);
    }
  };

  const harnessMap = useMemo(() => {
    const m = new Map<string, HarnessStatus>();
    for (const h of config?.harnesses ?? []) {
      m.set(h.id, h);
    }
    return m;
  }, [config?.harnesses]);

  const allDocNames = useMemo(() => {
    const set = new Set<string>(Array.from(CORE_CONTEXT_FILES));
    for (const d of docs) {
      if (d.filename) set.add(d.filename);
    }
    return Array.from(set);
  }, [docs]);

  const brainDirPrefix = config?.brain_dir ? `${config.brain_dir}/` : '';

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
      <BrainTopBar
        title="Persona & Agents"
        subtitle={config?.brain_dir || undefined}
        liveEnabled={liveEnabled}
        togglingLive={togglingLive}
        wsConnected={wsConnected}
        rightSlot={
          <Button
            variant="ghost"
            size="xs"
            loading={refreshing}
            icon={<RefreshCw className="h-3.5 w-3.5" />}
            onClick={() => void loadAll(true)}
            title="Re-ler arquivos YAML/MD do disco"
          >
            <span className="hidden sm:inline">Reload Disk</span>
          </Button>
        }
        onToggleLive={onToggleLive}
      />

      {/* Studio Sub-Navigation */}
      <div className="flex h-11 shrink-0 items-center gap-1.5 overflow-x-auto border-b border-line-subtle bg-surface px-4">
        <button
          type="button"
          onClick={() => handleSwitchTab('context')}
          className={`inline-flex h-[30px] items-center gap-1.5 rounded-md border px-3 text-[12.2px] whitespace-nowrap transition-colors cursor-pointer ${
            activeTab === 'context'
              ? 'border-accent/35 bg-accent-soft font-semibold text-accent'
              : 'border-transparent font-medium text-ink-secondary hover:bg-elevated hover:text-ink'
          }`}
        >
          <span>Context Docs</span>
          <span className="font-mono text-[11px] opacity-80">(context/*.md)</span>
        </button>

        <button
          type="button"
          onClick={() => handleSwitchTab('agents')}
          className={`inline-flex h-[30px] items-center gap-1.5 rounded-md border px-3 text-[12.2px] whitespace-nowrap transition-colors cursor-pointer ${
            activeTab === 'agents'
              ? 'border-accent/35 bg-accent-soft font-semibold text-accent'
              : 'border-transparent font-medium text-ink-secondary hover:bg-elevated hover:text-ink'
          }`}
        >
          <span>CLI Agents</span>
          <span className="font-mono text-[11px] opacity-80">(agents/*.yaml)</span>
        </button>

        <button
          type="button"
          onClick={() => handleSwitchTab('cases')}
          className={`inline-flex h-[30px] items-center gap-1.5 rounded-md border px-3 text-[12.2px] whitespace-nowrap transition-colors cursor-pointer ${
            activeTab === 'cases'
              ? 'border-accent/35 bg-accent-soft font-semibold text-accent'
              : 'border-transparent font-medium text-ink-secondary hover:bg-elevated hover:text-ink'
          }`}
        >
          <span>Calibration Cases</span>
          <span className="rounded bg-elevated px-1.5 py-0 font-mono text-[10.5px] tabular-nums">
            {cases.length}
          </span>
        </button>
      </div>

      {loading ? (
        <div className="flex flex-1 items-center justify-center gap-2 text-[13px] text-ink-muted">
          <Loader2 className="h-4 w-4 animate-spin" />
          Lendo arquivos sincronizados no disco…
        </div>
      ) : activeTab === 'context' ? (
        /* ==================================================================
           SUB-TAB 1: Context Docs (context/*.md)
           ================================================================== */
        <div className="flex min-h-0 flex-1 overflow-hidden">
          <aside className="flex w-[300px] shrink-0 flex-col gap-2 overflow-y-auto border-r border-line-subtle bg-rail p-3">
            <div className="flex items-center justify-between">
              <span className="font-mono text-[10.5px] font-semibold uppercase tracking-wider text-ink-muted">
                context/*.md
              </span>
              <Button
                variant="secondary"
                size="xs"
                icon={<Plus className="h-3 w-3" />}
                onClick={() => setCreatingDoc((v) => !v)}
              >
                New Doc
              </Button>
            </div>

            {creatingDoc && (
              <div className="flex items-center gap-1.5 rounded-lg border border-line bg-surface p-2">
                <input
                  type="text"
                  value={newDocName}
                  onChange={(e) => setNewDocName(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') void handleCreateDoc();
                    if (e.key === 'Escape') setCreatingDoc(false);
                  }}
                  placeholder="playbook.md"
                  autoFocus
                  className="h-7 min-w-0 flex-1 rounded border border-line bg-canvas px-2 font-mono text-[11.5px] text-ink outline-none focus:border-accent"
                />
                <Button variant="primary" size="xs" onClick={() => void handleCreateDoc()}>
                  Criar
                </Button>
              </div>
            )}

            {docs.map((doc) => {
              const isAct = activeDoc?.filename === doc.filename;
              const lineCnt = (doc.content || '').split('\n').length;
              const desc =
                CONTEXT_DESCRIPTIONS[doc.filename] || doc.title || 'Contexto Markdown';

              return (
                <div
                  key={doc.filename}
                  onClick={() => handleSelectDoc(doc)}
                  className={`rounded-lg border p-2.5 transition-all cursor-pointer ${
                    isAct
                      ? 'border-accent/40 bg-elevated shadow-[inset_2px_0_0_var(--accent)]'
                      : 'border-line-subtle bg-surface hover:border-line hover:bg-elevated/60'
                  }`}
                >
                  <div className="mb-0.5 flex items-center justify-between gap-1.5">
                    <span className="truncate font-mono text-[12px] font-semibold text-ink">
                      context/{doc.filename}
                    </span>
                  </div>
                  <div className="mb-1 text-[11.2px] text-ink-secondary">{desc}</div>
                  <div className="font-mono text-[10px] text-ink-muted">
                    {lineCnt} linhas · sync: {formatRelativeAgo(doc.updated_at, nowMs)}
                  </div>
                </div>
              );
            })}
          </aside>

          <div className="flex min-w-0 flex-1 flex-col overflow-y-auto bg-canvas p-5">
            {!activeDoc ? (
              <EmptyState
                compact
                title="Nenhum arquivo de contexto"
                description="Crie um documento Markdown em context/ para alimentar os circuitos do Brain."
              />
            ) : (
              <>
                <div className="mb-3 flex flex-wrap items-center justify-between gap-3">
                  <div>
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-mono text-[14px] font-bold text-ink">
                        {brainDirPrefix}context/{activeDoc.filename}
                      </span>
                      <Badge size="sm" tone="success">
                        Disk-Synced
                      </Badge>
                      {docDirty && (
                        <Badge size="sm" tone="attention">
                          Unsaved edits
                        </Badge>
                      )}
                    </div>
                    <div className="mt-0.5 text-[12px] text-ink-secondary">
                      {CONTEXT_DESCRIPTIONS[activeDoc.filename] || activeDoc.title} · Última
                      gravação: {formatRelativeAgo(activeDoc.updated_at, nowMs)}
                    </div>
                  </div>

                  <div className="flex items-center gap-2">
                    {!CORE_CONTEXT_FILES.has(activeDoc.filename) && (
                      <Button
                        variant="danger"
                        size="sm"
                        icon={<Trash2 className="h-3.5 w-3.5" />}
                        onClick={() => void handleDeleteDoc(activeDoc)}
                      >
                        Excluir
                      </Button>
                    )}
                    <Button
                      variant="primary"
                      size="sm"
                      loading={savingDoc}
                      icon={<Save className="h-3.5 w-3.5" />}
                      onClick={() => void handleSaveDoc()}
                    >
                      Save to disk
                    </Button>
                  </div>
                </div>

                <textarea
                  value={docContentDraft}
                  onChange={(e) => {
                    setDocContentDraft(e.target.value);
                    setDocDirty(true);
                  }}
                  onKeyDown={(e) => {
                    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 's') {
                      e.preventDefault();
                      void handleSaveDoc();
                    }
                  }}
                  spellCheck={false}
                  className="min-h-[380px] w-full flex-1 resize-none rounded-lg border border-line bg-surface p-4 font-mono text-[12.5px] leading-[1.6] text-ink outline-none focus:border-accent"
                />
              </>
            )}
          </div>
        </div>
      ) : activeTab === 'agents' ? (
        /* ==================================================================
           SUB-TAB 2: CLI Agents (agents/*.yaml) + Detected Harnesses & Jev
           ================================================================== */
        <div className="flex min-h-0 flex-1 overflow-hidden">
          <aside className="flex w-[316px] shrink-0 flex-col gap-2.5 overflow-y-auto border-r border-line-subtle bg-rail p-3">
            {/* TypeSafe Jev & Host CLI Harness Status Card */}
            <div className="rounded-lg border border-line bg-surface p-3 space-y-2.5">
              <div className="flex items-center justify-between gap-2">
                <span className="inline-flex items-center gap-1.5 text-[12px] font-semibold text-ink">
                  <Zap className="h-3.5 w-3.5 text-status-attention" />
                  TypeSafe Jev (System 1)
                </span>
                <Badge
                  size="sm"
                  tone={config?.typesafe_key_configured ? 'success' : 'attention'}
                >
                  {config?.typesafe_key_configured ? 'TYPESAFE_API_KEY OK' : 'Fallback Mode'}
                </Badge>
              </div>

              <div className="flex items-center gap-1.5">
                <input
                  type="text"
                  value={jevUrlDraft}
                  onChange={(e) => setJevUrlDraft(e.target.value)}
                  placeholder="https://api.typesafe.ai"
                  className="h-7 min-w-0 flex-1 rounded border border-line bg-canvas px-2 font-mono text-[11px] text-ink outline-none focus:border-accent"
                />
                {jevUrlDraft.trim() !== (config?.jev_base_url || 'https://api.typesafe.ai') && (
                  <Button
                    variant="secondary"
                    size="xs"
                    loading={savingJevUrl}
                    onClick={() => void handleSaveJevUrl()}
                  >
                    Save
                  </Button>
                )}
              </div>

              {onOpenCredentialsSettings && (
                <button
                  type="button"
                  onClick={onOpenCredentialsSettings}
                  className="inline-flex items-center gap-1 text-[11px] font-medium text-accent hover:underline cursor-pointer"
                >
                  <KeyRound className="h-3 w-3" />
                  {config?.typesafe_key_configured
                    ? 'Manage TYPESAFE_API_KEY in Vault →'
                    : 'Configure TYPESAFE_API_KEY in Vault →'}
                </button>
              )}

              {/* Detected Local CLI Harnesses */}
              <div className="border-t border-line-subtle pt-2 space-y-1.5">
                <div className="font-mono text-[10px] font-semibold uppercase tracking-wider text-ink-muted">
                  Host CLI Subscriptions
                </div>
                {(['claude', 'codex', 'agy'] as const).map((hid) => {
                  const h = harnessMap.get(hid);
                  const ready = Boolean(h?.ready);
                  const installed = Boolean(h?.installed);
                  return (
                    <div
                      key={hid}
                      className="flex items-center justify-between gap-2 rounded border border-line-subtle bg-canvas px-2 py-1 text-[11px]"
                    >
                      <span className="inline-flex items-center gap-1.5 font-mono font-semibold text-ink">
                        <StatusDot
                          tone={ready ? 'success' : installed ? 'attention' : 'neutral'}
                          size="sm"
                        />
                        {hid}
                      </span>
                      <span className="truncate font-mono text-[10px] text-ink-secondary">
                        {ready
                          ? h?.auth_source || 'Ready'
                          : installed
                            ? 'Installed (unauthenticated)'
                            : 'Not detected'}
                      </span>
                    </div>
                  );
                })}
              </div>
            </div>

            {/* Agents List */}
            <div className="flex items-center justify-between pt-1">
              <span className="font-mono text-[10.5px] font-semibold uppercase tracking-wider text-ink-muted">
                CLI Agents (agents/*.yaml)
              </span>
              <Button
                variant="secondary"
                size="xs"
                icon={<Plus className="h-3 w-3" />}
                onClick={() => void handleCreateAgent()}
              >
                Novo Agente
              </Button>
            </div>

            {agents.map((item) => {
              const isAct = agentDraft?.id === item.id;
              const hStatus = harnessMap.get(item.harness);
              return (
                <div
                  key={item.id}
                  onClick={() => handleSelectAgent(item)}
                  className={`rounded-lg border p-2.5 transition-all cursor-pointer ${
                    isAct
                      ? 'border-accent/40 bg-elevated shadow-[inset_2px_0_0_var(--accent)]'
                      : 'border-line-subtle bg-surface hover:border-line hover:bg-elevated/60'
                  }`}
                >
                  <div className="mb-1 flex items-center justify-between gap-1.5">
                    <span className="truncate font-mono text-[12.2px] font-bold text-ink">
                      {item.id}
                    </span>
                    <Badge size="sm" tone="info">
                      <span className="font-mono">{item.harness}</span>
                    </Badge>
                  </div>
                  <div className="mb-1 text-[11.5px] text-ink-secondary">{item.name}</div>
                  <div
                    className={`font-mono text-[10px] ${
                      hStatus?.ready ? 'text-status-success' : 'text-ink-muted'
                    }`}
                  >
                    ● {hStatus?.ready ? 'Harness pronto' : `harness: ${item.harness}`} · max_turns:{' '}
                    {item.max_turns || 6}
                  </div>
                </div>
              );
            })}
          </aside>

          {/* Right Agent Spec Editor */}
          <div className="flex min-w-0 flex-1 flex-col overflow-y-auto bg-canvas p-5">
            {!agentDraft ? (
              <EmptyState
                compact
                title="Nenhum agente configurado"
                description="Crie um agente CLI (claude, codex ou agy) em agents/*.yaml."
              />
            ) : (
              <div className="max-w-4xl space-y-4">
                <div className="flex flex-wrap items-center justify-between gap-3 border-b border-line-subtle pb-3">
                  <div>
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-mono text-[15px] font-bold text-ink">
                        {brainDirPrefix}agents/{agentDraft.id}.yaml
                      </span>
                      <Badge size="sm" tone="success">
                        BYO Subscription · Host CLI
                      </Badge>
                      {agentDirty && (
                        <Badge size="sm" tone="attention">
                          Unsaved edits
                        </Badge>
                      )}
                    </div>
                    <div className="mt-1 font-mono text-[11.3px] text-ink-secondary">
                      {harnessMap.get(agentDraft.harness)?.binary_path
                        ? `Binary: ${harnessMap.get(agentDraft.harness)?.binary_path} (${
                            harnessMap.get(agentDraft.harness)?.auth_source || 'local'
                          })`
                        : `Harness configurado: ${agentDraft.harness}`}
                    </div>
                  </div>

                  <div className="flex items-center gap-2">
                    <Button
                      variant="secondary"
                      size="sm"
                      onClick={() => setAgentYamlMode((v) => !v)}
                    >
                      {agentYamlMode ? 'Visual Form' : 'Edit Raw YAML'}
                    </Button>
                    {agents.length > 1 && (
                      <Button
                        variant="danger"
                        size="sm"
                        icon={<Trash2 className="h-3.5 w-3.5" />}
                        onClick={() => void handleDeleteAgent(agentDraft)}
                      >
                        Excluir
                      </Button>
                    )}
                    <Button
                      variant="primary"
                      size="sm"
                      loading={savingAgent}
                      icon={<Save className="h-3.5 w-3.5" />}
                      onClick={() => void handleSaveAgent()}
                    >
                      Save Agent YAML
                    </Button>
                  </div>
                </div>

                {agentYamlMode ? (
                  <textarea
                    rows={18}
                    value={agentYamlDraft}
                    onChange={(e) => {
                      setAgentYamlDraft(e.target.value);
                      setAgentDirty(true);
                    }}
                    spellCheck={false}
                    className="w-full rounded-lg border border-line bg-surface p-3.5 font-mono text-[12.2px] leading-[1.58] text-ink outline-none focus:border-accent"
                  />
                ) : (
                  <>
                    <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                      <div>
                        <label className="mb-1 block text-[11px] font-semibold text-ink-secondary">
                          Título do Agente (name)
                        </label>
                        <input
                          type="text"
                          value={agentDraft.name}
                          onChange={(e) => updateAgentField({ name: e.target.value })}
                          className="h-8 w-full rounded-md border border-line bg-surface px-2.5 text-[12.5px] text-ink outline-none focus:border-accent"
                        />
                      </div>

                      <div>
                        <label className="mb-1 block text-[11px] font-semibold text-ink-secondary">
                          CLI Harness Local
                        </label>
                        <select
                          value={agentDraft.harness}
                          onChange={(e) => updateAgentField({ harness: e.target.value })}
                          className="h-8 w-full rounded-md border border-line bg-surface px-2 font-mono text-[12px] text-ink outline-none focus:border-accent"
                        >
                          {Object.entries(HARNESS_LABELS).map(([k, lbl]) => (
                            <option key={k} value={k}>
                              {lbl}
                            </option>
                          ))}
                        </select>
                      </div>
                    </div>

                    <div className="grid grid-cols-1 gap-3 sm:grid-cols-4">
                      <div className="sm:col-span-2">
                        <label className="mb-1 block text-[11px] font-semibold text-ink-secondary">
                          workdir (opcional no host)
                        </label>
                        <input
                          type="text"
                          value={agentDraft.workdir || ''}
                          onChange={(e) => updateAgentField({ workdir: e.target.value })}
                          placeholder="Default do servidor"
                          className="h-8 w-full rounded-md border border-line bg-surface px-2.5 font-mono text-[12px] text-ink outline-none focus:border-accent"
                        />
                      </div>

                      <div>
                        <label className="mb-1 block text-[11px] font-semibold text-ink-secondary">
                          max_turns
                        </label>
                        <input
                          type="number"
                          min={1}
                          max={50}
                          value={agentDraft.max_turns ?? 6}
                          onChange={(e) =>
                            updateAgentField({ max_turns: parseInt(e.target.value, 10) || 1 })
                          }
                          className="h-8 w-full rounded-md border border-line bg-surface px-2.5 font-mono text-[12px] text-ink outline-none focus:border-accent"
                        />
                      </div>

                      <div>
                        <label className="mb-1 block text-[11px] font-semibold text-ink-secondary">
                          timeout_sec
                        </label>
                        <input
                          type="number"
                          min={10}
                          max={900}
                          value={agentDraft.timeout_sec ?? 120}
                          onChange={(e) =>
                            updateAgentField({
                              timeout_sec: parseInt(e.target.value, 10) || 120,
                            })
                          }
                          className="h-8 w-full rounded-md border border-line bg-surface px-2.5 font-mono text-[12px] text-ink outline-none focus:border-accent"
                        />
                      </div>
                    </div>

                    <div>
                      <label className="mb-1 block text-[11px] font-semibold text-ink-secondary">
                        model (opcional — vazio usa o default da assinatura/CLI)
                      </label>
                      <input
                        type="text"
                        value={agentDraft.model || ''}
                        onChange={(e) => updateAgentField({ model: e.target.value })}
                        placeholder="ex: claude-sonnet-4-5, gpt-5, gemini-2.5-pro (ou vazio)"
                        className="h-8 w-full rounded-md border border-line bg-surface px-2.5 font-mono text-[12px] text-ink outline-none focus:border-accent"
                      />
                    </div>

                    <div>
                      <label className="mb-1.5 block text-[11px] font-semibold text-ink-secondary">
                        Context Docs (<code className="font-mono">context_files</code>)
                      </label>
                      <div className="flex flex-wrap gap-3 rounded-lg border border-line-subtle bg-surface p-3">
                        {allDocNames.map((fn) => {
                          const list = agentDraft.context_files || [];
                          const checked = list.includes(fn);
                          return (
                            <label
                              key={fn}
                              className="inline-flex items-center gap-2 text-[12px] text-ink-secondary cursor-pointer select-none"
                            >
                              <input
                                type="checkbox"
                                checked={checked}
                                onChange={() => {
                                  const next = checked
                                    ? list.filter((x) => x !== fn)
                                    : [...list, fn];
                                  updateAgentField({ context_files: next });
                                }}
                                className="h-3.5 w-3.5 accent-accent cursor-pointer"
                              />
                              <span className="font-mono">{fn}</span>
                            </label>
                          );
                        })}
                      </div>
                    </div>

                    <div>
                      <label className="mb-1 block text-[11px] font-semibold text-ink-secondary">
                        system_prompt
                      </label>
                      <textarea
                        rows={6}
                        value={agentDraft.system_prompt}
                        onChange={(e) => updateAgentField({ system_prompt: e.target.value })}
                        spellCheck={false}
                        className="w-full rounded-lg border border-line bg-surface p-3 font-mono text-[12px] leading-relaxed text-ink outline-none focus:border-accent"
                      />
                    </div>

                    <div>
                      <label className="mb-1 block text-[11px] font-semibold text-ink-secondary">
                        Preview <code className="font-mono">agents/{agentDraft.id}.yaml</code>
                      </label>
                      <pre className="overflow-x-auto rounded-lg border border-line-subtle bg-surface p-3 font-mono text-[11.4px] leading-relaxed text-ink-secondary">
                        {agentYamlDraft}
                      </pre>
                    </div>
                  </>
                )}
              </div>
            )}
          </div>
        </div>
      ) : (
        /* ==================================================================
           SUB-TAB 3: Calibration Cases (Regression Dataset)
           ================================================================== */
        <div className="flex-1 overflow-y-auto bg-canvas p-5">
          <div className="mx-auto flex max-w-4xl flex-col gap-3.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <h2 className="text-[15px] font-bold text-ink">
                  Calibration Cases (Testes de Regressão do Cérebro)
                </h2>
                <p className="text-[12.2px] text-ink-secondary">
                  Toda rejeição ou correção no Oversee vira um caso reproduzível para re-testar
                  limiares e prompts no Visual Canvas sem risco.
                </p>
              </div>
              <Badge size="sm" tone="accent">
                <span className="font-mono">{cases.length} casos salvos</span>
              </Badge>
            </div>

            {cases.length === 0 ? (
              <div className="rounded-xl border border-line bg-surface p-6">
                <EmptyState
                  compact
                  title="Nenhum caso de calibração ainda"
                  description="Quando você rejeitar ou calibrar uma ação no dock de Oversee em Threads, o snapshot da conversa aparecerá aqui para replay no Canvas."
                />
              </div>
            ) : (
              cases.map((cc) => {
                const firstMsg = cc.messages_snapshot?.[0];
                const lastMsg =
                  cc.messages_snapshot?.[cc.messages_snapshot.length - 1] ?? firstMsg;
                const sampleText =
                  lastMsg?.rendered_text || lastMsg?.raw_text || '(sem snapshot de mensagem)';

                return (
                  <div
                    key={cc.id}
                    className="flex flex-col gap-2.5 rounded-xl border border-line bg-surface p-4"
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="flex flex-wrap items-center gap-2">
                        <Badge
                          size="sm"
                          tone={cc.verdict === 'rejected' ? 'danger' : 'attention'}
                        >
                          {cc.verdict}
                        </Badge>
                        {cc.flow_id && (
                          <Badge size="sm" tone="info">
                            <span className="font-mono">Flow: {cc.flow_id}</span>
                          </Badge>
                        )}
                        <span className="font-mono text-[11px] text-ink-muted">
                          {formatRelativeAgo(cc.created_at, nowMs)}
                        </span>
                      </div>

                      <div className="flex items-center gap-1.5">
                        <Button
                          variant="ghost"
                          size="xs"
                          iconOnly
                          aria-label="Remover caso"
                          title="Remover caso de calibração"
                          icon={<Trash2 className="h-3.5 w-3.5" />}
                          onClick={() => void handleDeleteCalibrationCase(cc.id)}
                        />
                        <Button
                          variant="primary"
                          size="xs"
                          icon={<Play className="h-3 w-3 fill-current" />}
                          onClick={() => onRetestCaseInCanvas(cc)}
                        >
                          Re-testar no Canvas
                        </Button>
                      </div>
                    </div>

                    <div className="rounded-lg border border-line-subtle bg-canvas px-3 py-2 text-[12.2px] text-ink">
                      <div className="mb-0.5 font-mono text-[10.5px] uppercase text-ink-muted">
                        Snapshot da Conversa ({cc.messages_snapshot?.length || 0} msgs)
                      </div>
                      <div className="line-clamp-3 whitespace-pre-wrap">
                        {lastMsg?.author_name ? (
                          <strong className="font-semibold">{lastMsg.author_name}: </strong>
                        ) : null}
                        {sampleText}
                      </div>
                    </div>

                    <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                      <div className="rounded-lg border border-status-success/30 bg-status-success-soft px-3 py-2 text-[11.8px]">
                        <div className="font-semibold text-status-success">
                          Correção humana esperada:
                        </div>
                        <div className="mt-0.5 text-ink">{cc.expected_behavior}</div>
                      </div>

                      {cc.rule_added && (
                        <div className="rounded-lg border border-accent/30 bg-accent-soft px-3 py-2 text-[11.8px]">
                          <div className="font-semibold text-accent">
                            Regra anexada em calibration_rules.md:
                          </div>
                          <div className="mt-0.5 font-mono text-[11.2px] text-ink">
                            {cc.rule_added}
                          </div>
                        </div>
                      )}
                    </div>
                  </div>
                );
              })
            )}
          </div>
        </div>
      )}

      {toast && (
        <div className="fixed right-4 bottom-4 z-50 max-w-sm rounded-lg border border-line-strong bg-surface px-3.5 py-2.5 text-[12.2px] text-ink shadow-elevated">
          <div className="flex items-center gap-2">
            <span
              className={`h-2 w-2 shrink-0 rounded-full ${
                toast.tone === 'success'
                  ? 'bg-status-success'
                  : toast.tone === 'danger'
                    ? 'bg-status-danger'
                    : 'bg-status-info'
              }`}
            />
            <span>{toast.message}</span>
          </div>
        </div>
      )}
    </div>
  );
}
