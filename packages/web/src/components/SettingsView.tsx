import { useMemo, useState, type FormEvent } from 'react';
import {
  Bell,
  Check,
  CheckCircle2,
  Copy,
  Cpu,
  ExternalLink,
  Eye,
  EyeOff,
  Github,
  Globe,
  Info,
  KeyRound,
  Loader2,
  Lock,
  Plus,
  RefreshCw,
  Send,
  ShieldAlert,
  ShieldCheck,
  Sparkles,
  Terminal,
  Trash2,
  Unplug,
} from 'lucide-react';
import type {
  CreateNotificationRequest,
  CreateSecretRequest,
  NotificationChannel,
  NotificationEventType,
  NotificationKind,
  Project,
  SecretMeta,
  SecretScope,
} from '../types/api';
import { formatRelativeTime } from '../lib/format';

const QUICK_SECRET_KEYS = [
  'CLAUDE_CODE_OAUTH_TOKEN',
  'ANTHROPIC_API_KEY',
  'OPENAI_API_KEY',
  'GEMINI_API_KEY',
  'GITHUB_TOKEN',
  'DATABASE_URL',
];

const PROVIDER_SECRET_LABELS: Record<string, string> = {
  CLAUDE_CODE_OAUTH_TOKEN: 'Claude Code',
  ANTHROPIC_API_KEY: 'Claude Code',
  OPENAI_API_KEY: 'Codex',
  GEMINI_API_KEY: 'Antigravity',
  GOOGLE_APPLICATION_CREDENTIALS_JSON: 'Antigravity',
  GOOGLE_CLOUD_QUOTA_PROJECT: 'Antigravity',
  GOOGLE_CLOUD_LOCATION: 'Antigravity',
  GITHUB_TOKEN: 'GitHub',
};

// Note: GOOGLE_APPLICATION_CREDENTIALS_JSON is intentionally NOT in this set because it is
// multi-line JSON and must preserve valid JSON structure and whitespace.
const SINGLE_TOKEN_PROVIDER_KEYS = new Set([
  'CLAUDE_CODE_OAUTH_TOKEN',
  'ANTHROPIC_API_KEY',
  'OPENAI_API_KEY',
  'GEMINI_API_KEY',
  'GITHUB_TOKEN',
  'GIT_TOKEN',
]);

function escapeRegExp(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

/**
 * Normalizes single-token provider credentials copied from terminals (e.g. `claude setup-token`):
 * strips optional leading `export KEY=` / `KEY=`, matching surrounding quotes, and ALL whitespace
 * (including embedded spaces or CR/LF line-wraps).
 */
export function sanitizeProviderToken(key: string, raw: string): string {
  let val = raw.trim();
  if (!val) return '';

  const assignmentRe = new RegExp(`^(?:export\\s+)?${escapeRegExp(key)}\\s*=\\s*`, 'i');
  val = val.replace(assignmentRe, '').trim();

  if (
    val.length >= 2 &&
    ((val.startsWith('"') && val.endsWith('"')) || (val.startsWith("'") && val.endsWith("'")))
  ) {
    val = val.slice(1, -1);
  }

  return val.replace(/\s+/g, '');
}

const CLAUDE_SETUP_SNIPPET = 'claude setup-token';
const AGY_LOGIN_SNIPPET = 'agy login --no-browser';

function validateGoogleAdcJson(
  raw: string,
): { ok: true; value: string } | { ok: false; error: string } {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { ok: false, error: 'Cole o JSON de credenciais ADC antes de salvar.' };
  }
  try {
    const parsed: unknown = JSON.parse(trimmed);
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
      return {
        ok: false,
        error:
          'O JSON de credenciais deve ser um objeto JSON válido (ex: authorized_user ou service_account).',
      };
    }
    return { ok: true, value: trimmed };
  } catch {
    return {
      ok: false,
      error: 'JSON de credenciais inválido — verifique a sintaxe antes de salvar.',
    };
  }
}

const NOTIFICATION_EVENTS: { id: NotificationEventType; label: string }[] = [
  { id: 'needs_human', label: 'Needs Human' },
  { id: 'ready_for_review', label: 'Ready for Review' },
  { id: 'failed', label: 'Failed' },
  { id: 'budget_exceeded', label: 'Budget Exceeded' },
];

type ClaudeAuthTab = 'oauth' | 'api_key';
type AntigravityAuthTab = 'gemini_api_key' | 'cloud_adc';
type ProviderCardKey = 'claude' | 'antigravity' | 'openai' | 'github';

interface SettingsViewProps {
  secrets: SecretMeta[];
  notifications: NotificationChannel[];
  projects: Project[];
  nowMs: number;
  onRefresh: () => Promise<void>;
  onCreateSecret: (req: CreateSecretRequest) => Promise<void>;
  onDeleteSecret: (id: string) => Promise<void>;
  onCreateNotification: (req: CreateNotificationRequest) => Promise<void>;
  onDeleteNotification: (id: string) => Promise<void>;
  onTestNotification: (id: string) => Promise<void>;
}

function copyTextSafe(text: string): void {
  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    void navigator.clipboard.writeText(text).catch(() => {
      // Ignore clipboard permission denials in restricted contexts
    });
    return;
  }
  try {
    const el = document.createElement('textarea');
    el.value = text;
    el.setAttribute('readonly', '');
    el.style.position = 'fixed';
    el.style.opacity = '0';
    document.body.appendChild(el);
    el.select();
    document.execCommand('copy');
    document.body.removeChild(el);
  } catch {
    // Ignore fallback copy failure
  }
}

export function SettingsView({
  secrets,
  notifications,
  projects,
  nowMs,
  onRefresh,
  onCreateSecret,
  onDeleteSecret,
  onCreateNotification,
  onDeleteNotification,
  onTestNotification,
}: SettingsViewProps) {
  // Provider Auth cards state (local-only; never reset by background polling)
  const [claudeTab, setClaudeTab] = useState<ClaudeAuthTab>('oauth');
  const [claudeOAuthInput, setClaudeOAuthInput] = useState('');
  const [showClaudeOAuth, setShowClaudeOAuth] = useState(false);
  const [claudeApiKeyInput, setClaudeApiKeyInput] = useState('');
  const [showClaudeApiKey, setShowClaudeApiKey] = useState(false);
  const [copiedSetupCmd, setCopiedSetupCmd] = useState(false);

  const [antigravityTab, setAntigravityTab] = useState<AntigravityAuthTab>('gemini_api_key');
  const [geminiApiKeyInput, setGeminiApiKeyInput] = useState('');
  const [showGeminiApiKey, setShowGeminiApiKey] = useState(false);
  const [googleAdcJsonInput, setGoogleAdcJsonInput] = useState('');
  const [googleQuotaProjectInput, setGoogleQuotaProjectInput] = useState('');
  const [googleCloudLocationInput, setGoogleCloudLocationInput] = useState('');
  const [copiedAgyLoginCmd, setCopiedAgyLoginCmd] = useState(false);

  const [openaiKeyInput, setOpenaiKeyInput] = useState('');
  const [showOpenaiKey, setShowOpenaiKey] = useState(false);

  const [githubTokenInput, setGithubTokenInput] = useState('');
  const [showGithubToken, setShowGithubToken] = useState(false);

  const [busyProviderAction, setBusyProviderAction] = useState<string | null>(null);
  const [providerError, setProviderError] = useState<Record<ProviderCardKey, string | null>>({
    claude: null,
    antigravity: null,
    openai: null,
    github: null,
  });
  const [providerNotice, setProviderNotice] = useState<Record<ProviderCardKey, string | null>>({
    claude: null,
    antigravity: null,
    openai: null,
    github: null,
  });

  // Secret Vault form state
  const [scope, setScope] = useState<SecretScope>('global');
  const [secretProjectId, setSecretProjectId] = useState('');
  const [secretKey, setSecretKey] = useState('');
  const [secretValue, setSecretValue] = useState('');
  const [showSecretValue, setShowSecretValue] = useState(false);
  const [savingSecret, setSavingSecret] = useState(false);
  const [secretError, setSecretError] = useState<string | null>(null);
  const [deletingSecretId, setDeletingSecretId] = useState<string | null>(null);

  // Notification Channel form state
  const [chanName, setChanName] = useState('');
  const [chanKind, setChanKind] = useState<NotificationKind>('telegram');
  const [tgToken, setTgToken] = useState('');
  const [tgChatId, setTgChatId] = useState('');
  const [webhookUrl, setWebhookUrl] = useState('');
  const [webhookHeader, setWebhookHeader] = useState('');
  const [selectedEvents, setSelectedEvents] = useState<NotificationEventType[]>([
    'needs_human',
    'ready_for_review',
    'failed',
    'budget_exceeded',
  ]);
  const [savingChan, setSavingChan] = useState(false);
  const [chanError, setChanError] = useState<string | null>(null);
  const [testingChanId, setTestingChanId] = useState<string | null>(null);
  const [testedOkId, setTestedOkId] = useState<string | null>(null);
  const [deletingChanId, setDeletingChanId] = useState<string | null>(null);

  const projectMap = useMemo(() => new Map(projects.map((p) => [p.id, p])), [projects]);

  const globalProviderSecrets = useMemo(() => {
    let claudeOAuth: SecretMeta | undefined;
    let anthropicApiKey: SecretMeta | undefined;
    let geminiApiKey: SecretMeta | undefined;
    let googleAdcJson: SecretMeta | undefined;
    let googleQuotaProject: SecretMeta | undefined;
    let googleCloudLocation: SecretMeta | undefined;
    let openaiApiKey: SecretMeta | undefined;
    let githubToken: SecretMeta | undefined;

    for (const sec of secrets) {
      if (sec.scope !== 'global') continue;
      if (sec.key === 'CLAUDE_CODE_OAUTH_TOKEN') claudeOAuth = sec;
      else if (sec.key === 'ANTHROPIC_API_KEY') anthropicApiKey = sec;
      else if (sec.key === 'GEMINI_API_KEY') geminiApiKey = sec;
      else if (sec.key === 'GOOGLE_APPLICATION_CREDENTIALS_JSON') googleAdcJson = sec;
      else if (sec.key === 'GOOGLE_CLOUD_QUOTA_PROJECT') googleQuotaProject = sec;
      else if (sec.key === 'GOOGLE_CLOUD_LOCATION') googleCloudLocation = sec;
      else if (sec.key === 'OPENAI_API_KEY') openaiApiKey = sec;
      else if (sec.key === 'GITHUB_TOKEN') githubToken = sec;
    }

    return {
      claudeOAuth,
      anthropicApiKey,
      geminiApiKey,
      googleAdcJson,
      googleQuotaProject,
      googleCloudLocation,
      openaiApiKey,
      githubToken,
    };
  }, [secrets]);

  const flashProviderNotice = (card: ProviderCardKey, msg: string) => {
    setProviderNotice((prev) => ({ ...prev, [card]: msg }));
    window.setTimeout(() => {
      setProviderNotice((prev) => (prev[card] === msg ? { ...prev, [card]: null } : prev));
    }, 3200);
  };

  const handleCopySetupCommand = () => {
    copyTextSafe(CLAUDE_SETUP_SNIPPET);
    setCopiedSetupCmd(true);
    window.setTimeout(() => setCopiedSetupCmd(false), 1800);
  };

  const handleCopyAgyLoginCommand = () => {
    copyTextSafe(AGY_LOGIN_SNIPPET);
    setCopiedAgyLoginCmd(true);
    window.setTimeout(() => setCopiedAgyLoginCmd(false), 1800);
  };

  const saveGlobalProviderSecret = async (
    card: ProviderCardKey,
    actionId: string,
    key: string,
    rawValue: string,
    clearInput: () => void,
    successMsg: string,
  ) => {
    const cleanVal = sanitizeProviderToken(key, rawValue);
    if (!cleanVal) {
      setProviderError((prev) => ({ ...prev, [card]: 'Cole o token ou chave antes de salvar.' }));
      return;
    }
    setBusyProviderAction(actionId);
    setProviderError((prev) => ({ ...prev, [card]: null }));
    setProviderNotice((prev) => ({ ...prev, [card]: null }));
    try {
      await onCreateSecret({
        scope: 'global',
        key,
        value: cleanVal,
      });
      // Immediately clear plaintext from React state after write-only Vault save.
      clearInput();
      flashProviderNotice(card, successMsg);
    } catch (err) {
      setProviderError((prev) => ({
        ...prev,
        [card]: err instanceof Error ? err.message : 'Falha ao salvar credencial no cofre',
      }));
    } finally {
      setBusyProviderAction(null);
    }
  };

  const disconnectGlobalProviderSecret = async (
    card: ProviderCardKey,
    actionId: string,
    secretMeta: SecretMeta | undefined,
    successMsg: string,
  ) => {
    if (!secretMeta) return;
    setBusyProviderAction(actionId);
    setProviderError((prev) => ({ ...prev, [card]: null }));
    setProviderNotice((prev) => ({ ...prev, [card]: null }));
    try {
      await onDeleteSecret(secretMeta.id);
      flashProviderNotice(card, successMsg);
    } catch (err) {
      setProviderError((prev) => ({
        ...prev,
        [card]: err instanceof Error ? err.message : 'Falha ao remover credencial',
      }));
    } finally {
      setBusyProviderAction(null);
    }
  };

  const handleSaveClaudeOAuth = async (e: FormEvent) => {
    e.preventDefault();
    await saveGlobalProviderSecret(
      'claude',
      'save-claude-oauth',
      'CLAUDE_CODE_OAUTH_TOKEN',
      claudeOAuthInput,
      () => {
        setClaudeOAuthInput('');
        setShowClaudeOAuth(false);
      },
      'Assinatura conectada — token salvo com AES-256-GCM.',
    );
  };

  const handleSaveClaudeApiKey = async (e: FormEvent) => {
    e.preventDefault();
    await saveGlobalProviderSecret(
      'claude',
      'save-claude-apikey',
      'ANTHROPIC_API_KEY',
      claudeApiKeyInput,
      () => {
        setClaudeApiKeyInput('');
        setShowClaudeApiKey(false);
      },
      'API Key Anthropic salva no cofre global (LLM Proxy ativo).',
    );
  };

  const handleSaveGeminiApiKey = async (e: FormEvent) => {
    e.preventDefault();
    await saveGlobalProviderSecret(
      'antigravity',
      'save-gemini-apikey',
      'GEMINI_API_KEY',
      geminiApiKeyInput,
      () => {
        setGeminiApiKeyInput('');
        setShowGeminiApiKey(false);
      },
      'Gemini API Key salva no cofre global (LLM Proxy + budget_usd ativos).',
    );
  };

  const handleSaveGoogleAdc = async (e: FormEvent) => {
    e.preventDefault();
    const rawJson = googleAdcJsonInput.trim();
    const cleanQuotaProject = googleQuotaProjectInput.trim();
    const cleanLocation = googleCloudLocationInput.trim();

    let validatedJson: string | null = null;
    if (rawJson) {
      const check = validateGoogleAdcJson(rawJson);
      if (!check.ok) {
        setProviderError((prev) => ({ ...prev, antigravity: check.error }));
        return;
      }
      validatedJson = check.value;
    } else if (!globalProviderSecrets.googleAdcJson) {
      setProviderError((prev) => ({
        ...prev,
        antigravity: 'Cole o JSON de credenciais ADC antes de salvar.',
      }));
      return;
    } else if (!cleanQuotaProject && !cleanLocation) {
      setProviderError((prev) => ({
        ...prev,
        antigravity: 'Cole um novo JSON ou preencha os campos opcionais para atualizar.',
      }));
      return;
    }

    setBusyProviderAction('save-google-adc');
    setProviderError((prev) => ({ ...prev, antigravity: null }));
    setProviderNotice((prev) => ({ ...prev, antigravity: null }));
    try {
      if (validatedJson) {
        await onCreateSecret({
          scope: 'global',
          key: 'GOOGLE_APPLICATION_CREDENTIALS_JSON',
          value: validatedJson,
        });
      }
      if (cleanQuotaProject) {
        await onCreateSecret({
          scope: 'global',
          key: 'GOOGLE_CLOUD_QUOTA_PROJECT',
          value: cleanQuotaProject,
        });
      }
      if (cleanLocation) {
        await onCreateSecret({
          scope: 'global',
          key: 'GOOGLE_CLOUD_LOCATION',
          value: cleanLocation,
        });
      }
      // Immediately clear plaintext credentials from React state after write-only Vault save.
      setGoogleAdcJsonInput('');
      setGoogleQuotaProjectInput('');
      setGoogleCloudLocationInput('');
      flashProviderNotice(
        'antigravity',
        validatedJson
          ? 'Credenciais Google Cloud ADC salvas no cofre global com AES-256-GCM.'
          : 'Configuração opcional do Google Cloud ADC atualizada no cofre global.',
      );
    } catch (err) {
      setProviderError((prev) => ({
        ...prev,
        antigravity:
          err instanceof Error ? err.message : 'Falha ao salvar credenciais Google Cloud ADC',
      }));
    } finally {
      setBusyProviderAction(null);
    }
  };

  const handleRemoveGoogleAdc = async () => {
    const targets = [
      globalProviderSecrets.googleAdcJson,
      globalProviderSecrets.googleQuotaProject,
      globalProviderSecrets.googleCloudLocation,
    ].filter((sec): sec is SecretMeta => Boolean(sec));
    if (targets.length === 0) return;

    setBusyProviderAction('disconnect-google-adc');
    setProviderError((prev) => ({ ...prev, antigravity: null }));
    setProviderNotice((prev) => ({ ...prev, antigravity: null }));
    try {
      for (const sec of targets) {
        await onDeleteSecret(sec.id);
      }
      flashProviderNotice(
        'antigravity',
        'Credenciais Google Cloud ADC removidas do cofre global.',
      );
    } catch (err) {
      setProviderError((prev) => ({
        ...prev,
        antigravity:
          err instanceof Error ? err.message : 'Falha ao remover credenciais Google Cloud ADC',
      }));
    } finally {
      setBusyProviderAction(null);
    }
  };

  const handleSaveOpenaiKey = async (e: FormEvent) => {
    e.preventDefault();
    await saveGlobalProviderSecret(
      'openai',
      'save-openai',
      'OPENAI_API_KEY',
      openaiKeyInput,
      () => {
        setOpenaiKeyInput('');
        setShowOpenaiKey(false);
      },
      'API Key OpenAI salva no cofre global.',
    );
  };

  const handleSaveGithubToken = async (e: FormEvent) => {
    e.preventDefault();
    await saveGlobalProviderSecret(
      'github',
      'save-github',
      'GITHUB_TOKEN',
      githubTokenInput,
      () => {
        setGithubTokenInput('');
        setShowGithubToken(false);
      },
      'Token GitHub salvo no cofre global.',
    );
  };

  const handleAddSecret = async (e: FormEvent) => {
    e.preventDefault();
    const cleanKey = secretKey.trim();
    const cleanValue = SINGLE_TOKEN_PROVIDER_KEYS.has(cleanKey)
      ? sanitizeProviderToken(cleanKey, secretValue)
      : secretValue;
    if (!cleanKey || !cleanValue) {
      setSecretError('Informe a chave e o valor do segredo.');
      return;
    }
    if (scope === 'project' && !secretProjectId) {
      setSecretError('Selecione o projeto para segredo com escopo de projeto.');
      return;
    }
    setSavingSecret(true);
    setSecretError(null);
    try {
      await onCreateSecret({
        scope,
        project_id: scope === 'project' ? secretProjectId : undefined,
        key: cleanKey,
        value: cleanValue,
      });
      setSecretKey('');
      setSecretValue('');
      setShowSecretValue(false);
    } catch (err) {
      setSecretError(err instanceof Error ? err.message : 'Falha ao salvar segredo');
    } finally {
      setSavingSecret(false);
    }
  };

  const handleDeleteSecret = async (id: string) => {
    setDeletingSecretId(id);
    setSecretError(null);
    try {
      await onDeleteSecret(id);
    } catch (err) {
      setSecretError(err instanceof Error ? err.message : 'Falha ao remover segredo');
    } finally {
      setDeletingSecretId(null);
    }
  };

  const toggleEvent = (ev: NotificationEventType) => {
    setSelectedEvents((prev) =>
      prev.includes(ev) ? prev.filter((item) => item !== ev) : [...prev, ev],
    );
  };

  const handleAddNotification = async (e: FormEvent) => {
    e.preventDefault();
    if (!chanName.trim()) {
      setChanError('Informe um nome para o canal.');
      return;
    }
    if (selectedEvents.length === 0) {
      setChanError('Selecione ao menos um evento para notificar.');
      return;
    }

    const config: Record<string, unknown> = {};
    if (chanKind === 'telegram') {
      if (!tgToken.trim() || !tgChatId.trim()) {
        setChanError('Informe o Bot Token e o Chat ID do Telegram.');
        return;
      }
      config.bot_token = tgToken.trim();
      config.chat_id = tgChatId.trim();
    } else if (chanKind === 'discord' || chanKind === 'slack') {
      if (!webhookUrl.trim()) {
        setChanError('Informe a Webhook URL do canal.');
        return;
      }
      config.webhook_url = webhookUrl.trim();
      config.url = webhookUrl.trim();
    } else {
      if (!webhookUrl.trim()) {
        setChanError('Informe a URL de destino do webhook.');
        return;
      }
      config.url = webhookUrl.trim();
      if (webhookHeader.trim()) config.secret = webhookHeader.trim();
    }

    setSavingChan(true);
    setChanError(null);
    try {
      await onCreateNotification({
        name: chanName.trim(),
        kind: chanKind,
        config,
        events: selectedEvents,
        enabled: true,
      });
      setChanName('');
      setTgToken('');
      setTgChatId('');
      setWebhookUrl('');
      setWebhookHeader('');
    } catch (err) {
      setChanError(err instanceof Error ? err.message : 'Falha ao salvar canal');
    } finally {
      setSavingChan(false);
    }
  };

  const handleTestNotification = async (id: string) => {
    setTestingChanId(id);
    setChanError(null);
    try {
      await onTestNotification(id);
      setTestedOkId(id);
      window.setTimeout(() => setTestedOkId((cur) => (cur === id ? null : cur)), 2500);
    } catch (err) {
      setChanError(err instanceof Error ? err.message : 'Falha ao testar canal');
    } finally {
      setTestingChanId(null);
    }
  };

  const handleDeleteNotification = async (id: string) => {
    setDeletingChanId(id);
    setChanError(null);
    try {
      await onDeleteNotification(id);
    } catch (err) {
      setChanError(err instanceof Error ? err.message : 'Falha ao remover canal');
    } finally {
      setDeletingChanId(null);
    }
  };

  const {
    claudeOAuth,
    anthropicApiKey,
    geminiApiKey,
    googleAdcJson,
    googleQuotaProject,
    googleCloudLocation,
    openaiApiKey,
    githubToken,
  } = globalProviderSecrets;
  const claudeStatus = claudeOAuth ? 'oauth' : anthropicApiKey ? 'api_key' : 'fallback';
  const antigravityStatus = googleAdcJson
    ? 'cloud_adc'
    : geminiApiKey
      ? 'gemini_api_key'
      : 'unconfigured';
  const hasGoogleAdcConfig = Boolean(googleAdcJson || googleQuotaProject || googleCloudLocation);
  const canSubmitGoogleAdc =
    busyProviderAction === null &&
    (Boolean(googleAdcJsonInput.trim()) ||
      (Boolean(googleAdcJson) &&
        (Boolean(googleQuotaProjectInput.trim()) || Boolean(googleCloudLocationInput.trim()))));

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-zinc-950">
      {/* Header */}
      <header className="flex flex-wrap items-center justify-between gap-3 border-b border-zinc-800/80 bg-[#0b0c0f] px-5 py-3.5">
        <div className="flex items-center gap-3">
          <div className="flex h-9 w-9 items-center justify-center rounded-lg border border-zinc-800 bg-zinc-900 text-emerald-400">
            <ShieldCheck className="h-4.5 w-4.5" />
          </div>
          <div>
            <h2 className="text-sm font-semibold text-zinc-100">Segredos & Alertas Push</h2>
            <p className="text-xs text-zinc-400">
              Provedores & contas (Auth), cofre AES-256-GCM (write-only) e canais de notificação acionável
            </p>
          </div>
        </div>

        <button
          type="button"
          onClick={() => void onRefresh()}
          className="inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs font-medium text-zinc-300 transition hover:border-zinc-700 hover:text-zinc-100"
        >
          <RefreshCw className="h-3.5 w-3.5" />
          Atualizar
        </button>
      </header>

      <div className="flex-1 overflow-y-auto p-5 space-y-6">
        {/* TOP: Provedores & Contas (Auth) */}
        <section aria-labelledby="providers-auth-heading" className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h3
              id="providers-auth-heading"
              className="flex items-center gap-2 text-xs font-semibold uppercase tracking-wider text-zinc-200"
            >
              <Sparkles className="h-3.5 w-3.5 text-emerald-400" />
              Provedores & Contas (Auth)
            </h3>
            <span className="rounded-full border border-zinc-800 bg-[#0d0e12] px-2.5 py-0.5 font-mono text-[10px] text-zinc-400">
              Precedência global: Cofre do Painel → Fallback do Node
            </span>
          </div>

          {/* Primary Card: Claude Code */}
          <div
            className={`rounded-xl border bg-[#0d0e12] p-4 sm:p-5 space-y-4 transition ${
              claudeStatus === 'oauth'
                ? 'border-emerald-500/35 shadow-[0_0_0_1px_rgba(16,185,129,0.08)]'
                : claudeStatus === 'api_key'
                  ? 'border-sky-500/35 shadow-[0_0_0_1px_rgba(14,165,233,0.08)]'
                  : 'border-zinc-800'
            }`}
          >
            {/* Card Header */}
            <div className="flex flex-wrap items-start justify-between gap-3">
              <div className="flex items-start gap-3">
                <div
                  className={`flex h-10 w-10 shrink-0 items-center justify-center rounded-xl border ${
                    claudeStatus === 'oauth'
                      ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-400'
                      : claudeStatus === 'api_key'
                        ? 'border-sky-500/35 bg-sky-500/10 text-sky-400'
                        : 'border-zinc-800 bg-zinc-900 text-zinc-300'
                  }`}
                >
                  <Terminal className="h-4.5 w-4.5" />
                </div>
                <div>
                  <div className="flex flex-wrap items-center gap-2">
                    <h4 className="text-sm font-semibold text-zinc-100">Claude Code</h4>
                    <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.2 font-mono text-[10px] text-zinc-400">
                      cli_adapter=claude-code
                    </span>
                  </div>
                  <p className="mt-0.5 text-xs text-zinc-400">
                    Credencial global da frota — substitui automaticamente o OAuth local de cada node
                  </p>
                </div>
              </div>

              {/* Dynamic Status Pill */}
              <div className="flex flex-col items-start sm:items-end gap-1">
                {claudeStatus === 'oauth' ? (
                  <>
                    <span className="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/40 bg-emerald-500/12 px-2.5 py-0.5 text-[11px] font-semibold text-emerald-300">
                      <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />
                      Conectado via Assinatura
                    </span>
                    <span className="font-mono text-[10px] text-zinc-400">
                      CLAUDE_CODE_OAUTH_TOKEN • zero custo por token
                      {claudeOAuth?.updated_at && (
                        <> • {formatRelativeTime(claudeOAuth.updated_at, nowMs)}</>
                      )}
                    </span>
                  </>
                ) : claudeStatus === 'api_key' ? (
                  <>
                    <span className="inline-flex items-center gap-1.5 rounded-full border border-sky-500/40 bg-sky-500/12 px-2.5 py-0.5 text-[11px] font-semibold text-sky-300">
                      <span className="h-1.5 w-1.5 rounded-full bg-sky-400" />
                      Conectado via API Key
                    </span>
                    <span className="font-mono text-[10px] text-zinc-400">
                      ANTHROPIC_API_KEY • proxy + budget
                      {anthropicApiKey?.updated_at && (
                        <> • {formatRelativeTime(anthropicApiKey.updated_at, nowMs)}</>
                      )}
                    </span>
                  </>
                ) : (
                  <>
                    <span className="inline-flex items-center gap-1.5 rounded-full border border-amber-500/35 bg-amber-500/10 px-2.5 py-0.5 text-[11px] font-semibold text-amber-300">
                      <span className="h-1.5 w-1.5 rounded-full bg-amber-400" />
                      Fallback do Node
                    </span>
                    <span className="font-mono text-[10px] text-zinc-500">
                      Sem credencial no painel
                    </span>
                  </>
                )}
              </div>
            </div>

            {/* Mode Switcher Tabs */}
            <div className="flex flex-wrap items-center justify-between gap-2 border-t border-zinc-800/80 pt-3.5">
              <div
                role="tablist"
                aria-label="Modo de autenticação Claude Code"
                className="inline-flex rounded-lg border border-zinc-800 bg-zinc-950 p-1"
              >
                <button
                  type="button"
                  role="tab"
                  aria-selected={claudeTab === 'oauth'}
                  onClick={() => setClaudeTab('oauth')}
                  className={`inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-xs font-medium transition ${
                    claudeTab === 'oauth'
                      ? 'bg-emerald-500/15 text-emerald-300 ring-1 ring-emerald-500/40'
                      : 'text-zinc-400 hover:text-zinc-200'
                  }`}
                >
                  {claudeOAuth && <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />}
                  Assinatura (Recomendado)
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={claudeTab === 'api_key'}
                  onClick={() => setClaudeTab('api_key')}
                  className={`inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-xs font-medium transition ${
                    claudeTab === 'api_key'
                      ? 'bg-sky-500/15 text-sky-300 ring-1 ring-sky-500/40'
                      : 'text-zinc-400 hover:text-zinc-200'
                  }`}
                >
                  {anthropicApiKey && <span className="h-1.5 w-1.5 rounded-full bg-sky-400" />}
                  API Key
                </button>
              </div>

              {claudeOAuth && anthropicApiKey && (
                <span className="font-mono text-[10px] text-zinc-500">
                  Ambas no cofre • Assinatura tem prioridade sem <code className="text-zinc-400">budget_usd</code>
                </span>
              )}
            </div>

            {providerError.claude && (
              <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
                {providerError.claude}
              </div>
            )}
            {providerNotice.claude && (
              <div className="flex items-center gap-2 rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">
                <CheckCircle2 className="h-3.5 w-3.5 shrink-0 text-emerald-400" />
                <span>{providerNotice.claude}</span>
              </div>
            )}

            {claudeTab === 'oauth' ? (
              <div className="grid grid-cols-1 gap-3.5 lg:grid-cols-2">
                {/* Step 1: Terminal snippet */}
                <div className="rounded-lg border border-zinc-800/85 bg-zinc-950/70 p-3.5 space-y-2.5">
                  <div className="flex items-center gap-2">
                    <span className="flex h-5 w-5 items-center justify-center rounded-full border border-emerald-500/40 bg-emerald-500/10 font-mono text-[10px] font-semibold text-emerald-300">
                      1
                    </span>
                    <span className="text-xs font-semibold text-zinc-200">
                      Gere o token de assinatura
                    </span>
                  </div>
                  <p className="text-[11px] leading-relaxed text-zinc-400">
                    Rode no Mac para gerar um token de 1 ano usando sua assinatura Claude, sem custo por token de API.
                  </p>
                  <div className="flex items-center justify-between gap-2 rounded-lg border border-zinc-800 bg-[#08090c] px-3 py-2">
                    <code className="truncate font-mono text-xs text-emerald-300">
                      <span className="mr-1.5 select-none text-zinc-600">$</span>
                      {CLAUDE_SETUP_SNIPPET}
                    </code>
                    <button
                      type="button"
                      onClick={handleCopySetupCommand}
                      className="inline-flex shrink-0 items-center gap-1 rounded-md border border-zinc-700/80 bg-zinc-900 px-2.5 py-1 text-[11px] font-medium text-zinc-200 transition hover:border-emerald-500/50 hover:text-emerald-300"
                    >
                      {copiedSetupCmd ? (
                        <>
                          <Check className="h-3 w-3 text-emerald-400" />
                          Copiado
                        </>
                      ) : (
                        <>
                          <Copy className="h-3 w-3" />
                          Copiar
                        </>
                      )}
                    </button>
                  </div>
                </div>

                {/* Step 2: Paste token */}
                <form
                  onSubmit={handleSaveClaudeOAuth}
                  className="flex flex-col justify-between rounded-lg border border-zinc-800/85 bg-zinc-950/70 p-3.5 space-y-3"
                >
                  <div className="space-y-2">
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center gap-2">
                        <span className="flex h-5 w-5 items-center justify-center rounded-full border border-emerald-500/40 bg-emerald-500/10 font-mono text-[10px] font-semibold text-emerald-300">
                          2
                        </span>
                        <label
                          htmlFor="claude-oauth-token-input"
                          className="text-xs font-semibold text-zinc-200"
                        >
                          Cole o token no Cofre Global
                        </label>
                      </div>
                      <span className="font-mono text-[10px] text-zinc-500">write-only</span>
                    </div>

                    <div className="relative">
                      <input
                        id="claude-oauth-token-input"
                        type={showClaudeOAuth ? 'text' : 'password'}
                        value={claudeOAuthInput}
                        onChange={(e) => setClaudeOAuthInput(e.target.value)}
                        placeholder="Cole o token sk-ant-oat01-..."
                        autoComplete="off"
                        spellCheck={false}
                        className="w-full rounded-lg border border-zinc-800 bg-[#08090c] py-2 pl-3 pr-9 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                      />
                      <button
                        type="button"
                        onClick={() => setShowClaudeOAuth((v) => !v)}
                        className="absolute right-2.5 top-1/2 -translate-y-1/2 text-zinc-500 hover:text-zinc-300"
                        aria-label={showClaudeOAuth ? 'Ocultar token Claude' : 'Mostrar token Claude'}
                      >
                        {showClaudeOAuth ? (
                          <EyeOff className="h-3.5 w-3.5" />
                        ) : (
                          <Eye className="h-3.5 w-3.5" />
                        )}
                      </button>
                    </div>
                  </div>

                  <div className="flex flex-wrap items-center justify-end gap-2">
                    {claudeOAuth && (
                      <button
                        type="button"
                        onClick={() =>
                          void disconnectGlobalProviderSecret(
                            'claude',
                            'disconnect-claude-oauth',
                            claudeOAuth,
                            'Assinatura desconectada do cofre global.',
                          )
                        }
                        disabled={busyProviderAction !== null}
                        className="inline-flex items-center gap-1.5 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-1.5 text-xs font-medium text-rose-200 transition hover:bg-rose-500/20 disabled:opacity-50"
                      >
                        {busyProviderAction === 'disconnect-claude-oauth' ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        ) : (
                          <Unplug className="h-3.5 w-3.5" />
                        )}
                        Desconectar
                      </button>
                    )}
                    <button
                      type="submit"
                      disabled={busyProviderAction !== null || !claudeOAuthInput.trim()}
                      className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
                    >
                      {busyProviderAction === 'save-claude-oauth' ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <ShieldCheck className="h-3.5 w-3.5" />
                      )}
                      {claudeOAuth ? 'Atualizar Token' : 'Conectar Assinatura'}
                    </button>
                  </div>
                </form>
              </div>
            ) : (
              <form
                onSubmit={handleSaveClaudeApiKey}
                className="rounded-lg border border-zinc-800/85 bg-zinc-950/70 p-3.5 space-y-3"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <label
                    htmlFor="claude-apikey-input"
                    className="text-xs font-semibold text-zinc-200"
                  >
                    Anthropic API Key (<code className="font-mono text-sky-300">ANTHROPIC_API_KEY</code>)
                  </label>
                  <span className="font-mono text-[10px] text-zinc-500">
                    LLM Proxy interno • controle de budget_usd
                  </span>
                </div>
                <p className="text-[11px] leading-relaxed text-zinc-400">
                  A chave real fica criptografada no Control Tower e nunca entra em texto plano na VM. Permite cobrar por token e aplicar limite de gasto por sessão.
                </p>
                <div className="flex flex-col gap-2 sm:flex-row sm:items-center">
                  <div className="relative flex-1">
                    <input
                      id="claude-apikey-input"
                      type={showClaudeApiKey ? 'text' : 'password'}
                      value={claudeApiKeyInput}
                      onChange={(e) => setClaudeApiKeyInput(e.target.value)}
                      placeholder="sk-ant-api03-..."
                      autoComplete="off"
                      spellCheck={false}
                      className="w-full rounded-lg border border-zinc-800 bg-[#08090c] py-2 pl-3 pr-9 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-sky-500/60 focus:outline-none"
                    />
                    <button
                      type="button"
                      onClick={() => setShowClaudeApiKey((v) => !v)}
                      className="absolute right-2.5 top-1/2 -translate-y-1/2 text-zinc-500 hover:text-zinc-300"
                      aria-label={showClaudeApiKey ? 'Ocultar API Key Anthropic' : 'Mostrar API Key Anthropic'}
                    >
                      {showClaudeApiKey ? (
                        <EyeOff className="h-3.5 w-3.5" />
                      ) : (
                        <Eye className="h-3.5 w-3.5" />
                      )}
                    </button>
                  </div>

                  <div className="flex items-center justify-end gap-2 shrink-0">
                    {anthropicApiKey && (
                      <button
                        type="button"
                        onClick={() =>
                          void disconnectGlobalProviderSecret(
                            'claude',
                            'disconnect-claude-apikey',
                            anthropicApiKey,
                            'API Key Anthropic removida do cofre global.',
                          )
                        }
                        disabled={busyProviderAction !== null}
                        className="inline-flex items-center gap-1.5 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-xs font-medium text-rose-200 transition hover:bg-rose-500/20 disabled:opacity-50"
                      >
                        {busyProviderAction === 'disconnect-claude-apikey' ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        ) : (
                          <Unplug className="h-3.5 w-3.5" />
                        )}
                        Desconectar
                      </button>
                    )}
                    <button
                      type="submit"
                      disabled={busyProviderAction !== null || !claudeApiKeyInput.trim()}
                      className="inline-flex items-center gap-1.5 rounded-lg bg-sky-500 px-3.5 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-sky-400 disabled:opacity-50"
                    >
                      {busyProviderAction === 'save-claude-apikey' ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <KeyRound className="h-3.5 w-3.5" />
                      )}
                      Salvar API Key
                    </button>
                  </div>
                </div>
              </form>
            )}
          </div>

          {/* Primary Card: Google Antigravity (agy) */}
          <div className="space-y-2">
            <div
              className={`rounded-xl border bg-[#0d0e12] p-4 sm:p-5 space-y-4 transition ${
                antigravityStatus === 'gemini_api_key'
                  ? 'border-emerald-500/35 shadow-[0_0_0_1px_rgba(16,185,129,0.08)]'
                  : antigravityStatus === 'cloud_adc'
                    ? 'border-sky-500/35 shadow-[0_0_0_1px_rgba(14,165,233,0.08)]'
                    : 'border-zinc-800'
              }`}
            >
              {/* Card Header */}
              <div className="flex flex-wrap items-start justify-between gap-3">
                <div className="flex items-start gap-3">
                  <div
                    className={`flex h-10 w-10 shrink-0 items-center justify-center rounded-xl border ${
                      antigravityStatus === 'gemini_api_key'
                        ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-400'
                        : antigravityStatus === 'cloud_adc'
                          ? 'border-sky-500/35 bg-sky-500/10 text-sky-400'
                          : 'border-zinc-800 bg-zinc-900 text-zinc-300'
                    }`}
                  >
                    <Sparkles className="h-4.5 w-4.5" />
                  </div>
                  <div>
                    <div className="flex flex-wrap items-center gap-2">
                      <h4 className="text-sm font-semibold text-zinc-100">
                        Google Antigravity (<code className="font-mono text-zinc-200">agy</code>)
                      </h4>
                      <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.2 font-mono text-[10px] text-zinc-400">
                        cli_adapter=antigravity
                      </span>
                    </div>
                    <p className="mt-0.5 text-xs text-zinc-400">
                      Credenciais headless para sessões autônomas com o Google Antigravity CLI via Gemini API ou Vertex / Cloud ADC
                    </p>
                  </div>
                </div>

                {/* Dynamic Status Pill */}
                <div className="flex flex-col items-start sm:items-end gap-1">
                  {antigravityStatus === 'gemini_api_key' ? (
                    <>
                      <span className="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/40 bg-emerald-500/12 px-2.5 py-0.5 text-[11px] font-semibold text-emerald-300">
                        <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />
                        Conectado · Gemini API
                      </span>
                      <span className="font-mono text-[10px] text-zinc-400">
                        GEMINI_API_KEY • proxy + budget
                        {geminiApiKey?.updated_at && (
                          <> • {formatRelativeTime(geminiApiKey.updated_at, nowMs)}</>
                        )}
                      </span>
                    </>
                  ) : antigravityStatus === 'cloud_adc' ? (
                    <>
                      <span className="inline-flex items-center gap-1.5 rounded-full border border-sky-500/40 bg-sky-500/12 px-2.5 py-0.5 text-[11px] font-semibold text-sky-300">
                        <span className="h-1.5 w-1.5 rounded-full bg-sky-400" />
                        Conectado · Cloud ADC
                      </span>
                      <span className="font-mono text-[10px] text-zinc-400">
                        GOOGLE_APPLICATION_CREDENTIALS_JSON
                        {googleAdcJson?.updated_at && (
                          <> • {formatRelativeTime(googleAdcJson.updated_at, nowMs)}</>
                        )}
                      </span>
                    </>
                  ) : (
                    <>
                      <span className="inline-flex items-center gap-1.5 rounded-full border border-zinc-700/80 bg-zinc-900 px-2.5 py-0.5 text-[11px] font-medium text-zinc-400">
                        <span className="h-1.5 w-1.5 rounded-full bg-zinc-500" />
                        Não configurado
                      </span>
                      <span className="font-mono text-[10px] text-zinc-500">
                        Sem chave no cofre • OAuth guiado na Timeline
                      </span>
                    </>
                  )}
                </div>
              </div>

              {/* Mode Switcher Tabs */}
              <div className="flex flex-wrap items-center justify-between gap-2 border-t border-zinc-800/80 pt-3.5">
                <div
                  role="tablist"
                  aria-label="Modo de autenticação Google Antigravity"
                  className="inline-flex flex-wrap rounded-lg border border-zinc-800 bg-zinc-950 p-1"
                >
                  <button
                    type="button"
                    role="tab"
                    aria-selected={antigravityTab === 'gemini_api_key'}
                    onClick={() => setAntigravityTab('gemini_api_key')}
                    className={`inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-xs font-medium transition ${
                      antigravityTab === 'gemini_api_key'
                        ? 'bg-emerald-500/15 text-emerald-300 ring-1 ring-emerald-500/40'
                        : 'text-zinc-400 hover:text-zinc-200'
                    }`}
                  >
                    {geminiApiKey && <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />}
                    Gemini API Key (Recomendado)
                  </button>
                  <button
                    type="button"
                    role="tab"
                    aria-selected={antigravityTab === 'cloud_adc'}
                    onClick={() => setAntigravityTab('cloud_adc')}
                    className={`inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-xs font-medium transition ${
                      antigravityTab === 'cloud_adc'
                        ? 'bg-sky-500/15 text-sky-300 ring-1 ring-sky-500/40'
                        : 'text-zinc-400 hover:text-zinc-200'
                    }`}
                  >
                    {googleAdcJson && <span className="h-1.5 w-1.5 rounded-full bg-sky-400" />}
                    Google Cloud ADC (Enterprise / Vertex)
                  </button>
                </div>

                {geminiApiKey && googleAdcJson && (
                  <span className="font-mono text-[10px] text-zinc-500">
                    Ambas no cofre • Cloud ADC tem prioridade sem{' '}
                    <code className="text-zinc-400">budget_usd</code>
                  </span>
                )}
              </div>

              {providerError.antigravity && (
                <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
                  {providerError.antigravity}
                </div>
              )}
              {providerNotice.antigravity && (
                <div className="flex items-center gap-2 rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">
                  <CheckCircle2 className="h-3.5 w-3.5 shrink-0 text-emerald-400" />
                  <span>{providerNotice.antigravity}</span>
                </div>
              )}

              {antigravityTab === 'gemini_api_key' ? (
                <form
                  onSubmit={handleSaveGeminiApiKey}
                  className="rounded-lg border border-zinc-800/85 bg-zinc-950/70 p-3.5 space-y-3"
                >
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <label
                      htmlFor="gemini-apikey-input"
                      className="text-xs font-semibold text-zinc-200"
                    >
                      Gemini Developer API Key (
                      <code className="font-mono text-emerald-300">GEMINI_API_KEY</code>)
                    </label>
                    <span className="font-mono text-[10px] text-zinc-500">
                      LLM Proxy interno • controle de budget_usd
                    </span>
                  </div>
                  <p className="text-[11px] leading-relaxed text-zinc-400">
                    Gere sua chave no{' '}
                    <a
                      href="https://aistudio.google.com/apikey"
                      target="_blank"
                      rel="noopener noreferrer"
                      className="inline-flex items-center gap-0.5 font-medium text-emerald-400 underline decoration-emerald-500/40 underline-offset-2 transition hover:text-emerald-300"
                    >
                      Google AI Studio
                      <ExternalLink className="h-2.5 w-2.5" />
                    </a>
                    . A chave real permanece criptografada no Control Tower e nunca entra em texto plano na VM, com suporte completo ao LLM Proxy e limite de gasto{' '}
                    <code className="font-mono text-zinc-300">budget_usd</code>.
                  </p>
                  <div className="flex flex-col gap-2 sm:flex-row sm:items-center">
                    <div className="relative flex-1">
                      <input
                        id="gemini-apikey-input"
                        type={showGeminiApiKey ? 'text' : 'password'}
                        value={geminiApiKeyInput}
                        onChange={(e) => setGeminiApiKeyInput(e.target.value)}
                        placeholder="AIza..."
                        autoComplete="off"
                        spellCheck={false}
                        className="w-full rounded-lg border border-zinc-800 bg-[#08090c] py-2 pl-3 pr-9 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                      />
                      <button
                        type="button"
                        onClick={() => setShowGeminiApiKey((v) => !v)}
                        className="absolute right-2.5 top-1/2 -translate-y-1/2 text-zinc-500 hover:text-zinc-300"
                        aria-label={
                          showGeminiApiKey ? 'Ocultar Gemini API Key' : 'Mostrar Gemini API Key'
                        }
                      >
                        {showGeminiApiKey ? (
                          <EyeOff className="h-3.5 w-3.5" />
                        ) : (
                          <Eye className="h-3.5 w-3.5" />
                        )}
                      </button>
                    </div>

                    <div className="flex items-center justify-end gap-2 shrink-0">
                      {geminiApiKey && (
                        <button
                          type="button"
                          onClick={() =>
                            void disconnectGlobalProviderSecret(
                              'antigravity',
                              'disconnect-gemini-apikey',
                              geminiApiKey,
                              'Gemini API Key removida do cofre global.',
                            )
                          }
                          disabled={busyProviderAction !== null}
                          className="inline-flex items-center gap-1.5 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-xs font-medium text-rose-200 transition hover:bg-rose-500/20 disabled:opacity-50"
                        >
                          {busyProviderAction === 'disconnect-gemini-apikey' ? (
                            <Loader2 className="h-3.5 w-3.5 animate-spin" />
                          ) : (
                            <Trash2 className="h-3.5 w-3.5" />
                          )}
                          Remover
                        </button>
                      )}
                      <button
                        type="submit"
                        disabled={busyProviderAction !== null || !geminiApiKeyInput.trim()}
                        className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
                      >
                        {busyProviderAction === 'save-gemini-apikey' ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        ) : (
                          <KeyRound className="h-3.5 w-3.5" />
                        )}
                        Salvar
                      </button>
                    </div>
                  </div>
                </form>
              ) : (
                <form
                  onSubmit={handleSaveGoogleAdc}
                  className="rounded-lg border border-zinc-800/85 bg-zinc-950/70 p-3.5 space-y-3"
                >
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <label
                      htmlFor="google-adc-json-input"
                      className="text-xs font-semibold text-zinc-200"
                    >
                      JSON de Credenciais ADC (
                      <code className="font-mono text-sky-300">
                        GOOGLE_APPLICATION_CREDENTIALS_JSON
                      </code>
                      )
                    </label>
                    <span className="font-mono text-[10px] text-zinc-500">
                      write-only • arquivo temporário 0600 na VM
                    </span>
                  </div>
                  <p className="text-[11px] leading-relaxed text-zinc-400">
                    Cole o JSON de Service Account ou Application Default Credentials (
                    <code className="font-mono text-zinc-300">
                      gcloud auth application-default login
                    </code>
                    ). Validado via <code className="font-mono text-zinc-300">JSON.parse</code>{' '}
                    antes de salvar e gravado em arquivo efêmero <code className="font-mono text-zinc-300">0600</code> removido ao encerrar a sessão.
                  </p>

                  {hasGoogleAdcConfig && (
                    <div className="flex flex-wrap items-center gap-1.5">
                      {googleAdcJson && (
                        <span className="inline-flex items-center gap-1 rounded-full border border-sky-500/35 bg-sky-500/10 px-2 py-0.5 font-mono text-[10px] text-sky-300">
                          <Check className="h-2.5 w-2.5" />
                          GOOGLE_APPLICATION_CREDENTIALS_JSON
                        </span>
                      )}
                      {googleQuotaProject && (
                        <span className="inline-flex items-center gap-1 rounded-full border border-zinc-700 bg-zinc-900 px-2 py-0.5 font-mono text-[10px] text-zinc-300">
                          <Check className="h-2.5 w-2.5 text-sky-400" />
                          GOOGLE_CLOUD_QUOTA_PROJECT
                        </span>
                      )}
                      {googleCloudLocation && (
                        <span className="inline-flex items-center gap-1 rounded-full border border-zinc-700 bg-zinc-900 px-2 py-0.5 font-mono text-[10px] text-zinc-300">
                          <Check className="h-2.5 w-2.5 text-sky-400" />
                          GOOGLE_CLOUD_LOCATION
                        </span>
                      )}
                    </div>
                  )}

                  <textarea
                    id="google-adc-json-input"
                    rows={5}
                    value={googleAdcJsonInput}
                    onChange={(e) => setGoogleAdcJsonInput(e.target.value)}
                    placeholder={
                      googleAdcJson
                        ? 'Credenciais JSON já armazenadas no cofre (cole aqui apenas se quiser substituir)...'
                        : '{\n  "type": "authorized_user",\n  "client_id": "...",\n  "quota_project_id": "..."\n}'
                    }
                    autoComplete="off"
                    spellCheck={false}
                    className="w-full resize-y rounded-lg border border-zinc-800 bg-[#08090c] p-3 font-mono text-[11px] leading-relaxed text-zinc-100 placeholder:text-zinc-600 focus:border-sky-500/60 focus:outline-none"
                  />

                  <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                    <div>
                      <label
                        htmlFor="google-quota-project-input"
                        className="mb-1 block text-[11px] font-medium text-zinc-400"
                      >
                        <code className="font-mono text-zinc-300">GOOGLE_CLOUD_QUOTA_PROJECT</code>{' '}
                        <span className="text-zinc-500">(opcional)</span>
                      </label>
                      <input
                        id="google-quota-project-input"
                        type="text"
                        value={googleQuotaProjectInput}
                        onChange={(e) => setGoogleQuotaProjectInput(e.target.value)}
                        placeholder={
                          googleQuotaProject
                            ? 'Configurado no cofre (informe para substituir)'
                            : 'ex: meu-projeto-gcp'
                        }
                        autoComplete="off"
                        spellCheck={false}
                        className="w-full rounded-lg border border-zinc-800 bg-[#08090c] px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-sky-500/60 focus:outline-none"
                      />
                    </div>
                    <div>
                      <label
                        htmlFor="google-cloud-location-input"
                        className="mb-1 block text-[11px] font-medium text-zinc-400"
                      >
                        <code className="font-mono text-zinc-300">GOOGLE_CLOUD_LOCATION</code>{' '}
                        <span className="text-zinc-500">(opcional)</span>
                      </label>
                      <select
                        id="google-cloud-location-input"
                        value={googleCloudLocationInput}
                        onChange={(e) => setGoogleCloudLocationInput(e.target.value)}
                        className="w-full rounded-lg border border-zinc-800 bg-[#08090c] px-3 py-2 font-mono text-xs text-zinc-100 focus:border-sky-500/60 focus:outline-none"
                      >
                        <option value="">
                          {googleCloudLocation
                            ? 'Manter atual no cofre'
                            : 'Padrão (não definir)'}
                        </option>
                        <option value="global">global</option>
                        <option value="us">us</option>
                        <option value="eu">eu</option>
                      </select>
                    </div>
                  </div>

                  <div className="flex flex-wrap items-center justify-end gap-2 pt-0.5">
                    {hasGoogleAdcConfig && (
                      <button
                        type="button"
                        onClick={() => void handleRemoveGoogleAdc()}
                        disabled={busyProviderAction !== null}
                        className="inline-flex items-center gap-1.5 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-1.5 text-xs font-medium text-rose-200 transition hover:bg-rose-500/20 disabled:opacity-50"
                      >
                        {busyProviderAction === 'disconnect-google-adc' ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        ) : (
                          <Trash2 className="h-3.5 w-3.5" />
                        )}
                        Remover
                      </button>
                    )}
                    <button
                      type="submit"
                      disabled={!canSubmitGoogleAdc}
                      className="inline-flex items-center gap-1.5 rounded-lg bg-sky-500 px-3.5 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-sky-400 disabled:opacity-50"
                    >
                      {busyProviderAction === 'save-google-adc' ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <ShieldCheck className="h-3.5 w-3.5" />
                      )}
                      Salvar
                    </button>
                  </div>
                </form>
              )}
            </div>

            {/* Personal Google OAuth Note */}
            <div className="flex flex-wrap items-center justify-between gap-2.5 rounded-xl border border-emerald-500/25 bg-[#0b0e0e] px-3.5 py-2.5 text-[11px] text-zinc-400">
              <div className="flex items-start gap-2.5 min-w-0 flex-1">
                <Info className="mt-0.5 h-3.5 w-3.5 shrink-0 text-emerald-400" />
                <p className="leading-relaxed">
                  <strong className="font-medium text-zinc-200">
                    Conta Google pessoal (OAuth guiado):
                  </strong>{' '}
                  basta deixar este card vazio e criar uma sessão com{' '}
                  <strong className="font-medium text-zinc-200">Antigravity</strong> (de preferência
                  com <strong className="font-medium text-zinc-200">Ambiente Persistente</strong>{' '}
                  para manter o login entre hibernações). A própria Control Tower exibirá o botão{' '}
                  <strong className="font-medium text-emerald-300">
                    Abrir link de login no Google
                  </strong>{' '}
                  e o campo para colar o código de autorização diretamente na{' '}
                  <strong className="font-medium text-zinc-200">Timeline</strong>. Se preferir o
                  fluxo manual, você ainda pode rodar{' '}
                  <code className="font-mono text-emerald-300">{AGY_LOGIN_SNIPPET}</code> na aba{' '}
                  <strong className="font-medium text-zinc-200">Terminal</strong> da VM.
                </p>
              </div>
              <button
                type="button"
                onClick={handleCopyAgyLoginCommand}
                className="inline-flex shrink-0 items-center gap-1 rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1 font-mono text-[10.5px] font-medium text-zinc-300 transition hover:border-emerald-500/40 hover:text-emerald-300"
              >
                {copiedAgyLoginCmd ? (
                  <>
                    <Check className="h-3 w-3 text-emerald-400" />
                    Copiado
                  </>
                ) : (
                  <>
                    <Copy className="h-3 w-3" />
                    Copiar comando
                  </>
                )}
              </button>
            </div>
          </div>

          {/* Secondary Cards Row: Codex (OpenAI) + GitHub */}
          <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
            {/* Codex (OpenAI) Card */}
            <form
              onSubmit={handleSaveOpenaiKey}
              className={`flex flex-col justify-between rounded-xl border bg-[#0d0e12] p-4 space-y-3.5 transition ${
                openaiApiKey ? 'border-emerald-500/30' : 'border-zinc-800'
              }`}
            >
              <div className="space-y-3">
                <div className="flex flex-wrap items-start justify-between gap-2">
                  <div className="flex items-start gap-2.5">
                    <div
                      className={`flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border ${
                        openaiApiKey
                          ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-400'
                          : 'border-zinc-800 bg-zinc-900 text-zinc-300'
                      }`}
                    >
                      <Cpu className="h-4 w-4" />
                    </div>
                    <div>
                      <h4 className="text-sm font-semibold text-zinc-100">Codex (OpenAI)</h4>
                      <p className="font-mono text-[10px] text-zinc-500">
                        OPENAI_API_KEY
                        {openaiApiKey?.updated_at && (
                          <> • atualizado {formatRelativeTime(openaiApiKey.updated_at, nowMs)}</>
                        )}
                      </p>
                    </div>
                  </div>

                  {openaiApiKey ? (
                    <span className="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/40 bg-emerald-500/12 px-2.5 py-0.5 text-[11px] font-semibold text-emerald-300">
                      <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />
                      Conectado
                    </span>
                  ) : (
                    <span className="inline-flex items-center gap-1.5 rounded-full border border-zinc-700/80 bg-zinc-900 px-2.5 py-0.5 text-[11px] font-medium text-zinc-400">
                      <span className="h-1.5 w-1.5 rounded-full bg-zinc-500" />
                      Não configurado
                    </span>
                  )}
                </div>

                <p className="text-[11px] leading-relaxed text-zinc-400">
                  Chave global usada em sessões com <code className="font-mono text-zinc-300">cli_adapter=codex</code> via LLM Proxy seguro do Control Tower.
                </p>

                {providerError.openai && (
                  <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
                    {providerError.openai}
                  </div>
                )}
                {providerNotice.openai && (
                  <div className="flex items-center gap-2 rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">
                    <CheckCircle2 className="h-3.5 w-3.5 shrink-0 text-emerald-400" />
                    <span>{providerNotice.openai}</span>
                  </div>
                )}

                <div className="relative">
                  <input
                    id="openai-apikey-input"
                    type={showOpenaiKey ? 'text' : 'password'}
                    value={openaiKeyInput}
                    onChange={(e) => setOpenaiKeyInput(e.target.value)}
                    placeholder="sk-..."
                    autoComplete="off"
                    spellCheck={false}
                    aria-label="OpenAI API Key"
                    className="w-full rounded-lg border border-zinc-800 bg-zinc-950 py-2 pl-3 pr-9 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                  />
                  <button
                    type="button"
                    onClick={() => setShowOpenaiKey((v) => !v)}
                    className="absolute right-2.5 top-1/2 -translate-y-1/2 text-zinc-500 hover:text-zinc-300"
                    aria-label={showOpenaiKey ? 'Ocultar chave OpenAI' : 'Mostrar chave OpenAI'}
                  >
                    {showOpenaiKey ? (
                      <EyeOff className="h-3.5 w-3.5" />
                    ) : (
                      <Eye className="h-3.5 w-3.5" />
                    )}
                  </button>
                </div>
              </div>

              <div className="flex flex-wrap items-center justify-end gap-2 pt-1">
                {openaiApiKey && (
                  <button
                    type="button"
                    onClick={() =>
                      void disconnectGlobalProviderSecret(
                        'openai',
                        'disconnect-openai',
                        openaiApiKey,
                        'Chave OpenAI removida do cofre global.',
                      )
                    }
                    disabled={busyProviderAction !== null}
                    className="inline-flex items-center gap-1.5 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-1.5 text-xs font-medium text-rose-200 transition hover:bg-rose-500/20 disabled:opacity-50"
                  >
                    {busyProviderAction === 'disconnect-openai' ? (
                      <Loader2 className="h-3.5 w-3.5 animate-spin" />
                    ) : (
                      <Unplug className="h-3.5 w-3.5" />
                    )}
                    Desconectar
                  </button>
                )}
                <button
                  type="submit"
                  disabled={busyProviderAction !== null || !openaiKeyInput.trim()}
                  className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
                >
                  {busyProviderAction === 'save-openai' ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <KeyRound className="h-3.5 w-3.5" />
                  )}
                  {openaiApiKey ? 'Atualizar Key' : 'Salvar API Key'}
                </button>
              </div>
            </form>

            {/* GitHub Card */}
            <form
              onSubmit={handleSaveGithubToken}
              className={`flex flex-col justify-between rounded-xl border bg-[#0d0e12] p-4 space-y-3.5 transition ${
                githubToken ? 'border-emerald-500/30' : 'border-zinc-800'
              }`}
            >
              <div className="space-y-3">
                <div className="flex flex-wrap items-start justify-between gap-2">
                  <div className="flex items-start gap-2.5">
                    <div
                      className={`flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border ${
                        githubToken
                          ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-400'
                          : 'border-zinc-800 bg-zinc-900 text-zinc-300'
                      }`}
                    >
                      <Github className="h-4 w-4" />
                    </div>
                    <div>
                      <h4 className="text-sm font-semibold text-zinc-100">
                        GitHub (Repos Privados & PRs)
                      </h4>
                      <p className="font-mono text-[10px] text-zinc-500">
                        GITHUB_TOKEN
                        {githubToken?.updated_at && (
                          <> • atualizado {formatRelativeTime(githubToken.updated_at, nowMs)}</>
                        )}
                      </p>
                    </div>
                  </div>

                  {githubToken ? (
                    <span className="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/40 bg-emerald-500/12 px-2.5 py-0.5 text-[11px] font-semibold text-emerald-300">
                      <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />
                      Token configurado
                    </span>
                  ) : (
                    <span className="inline-flex items-center gap-1.5 rounded-full border border-amber-500/35 bg-amber-500/10 px-2.5 py-0.5 text-[11px] font-semibold text-amber-300">
                      <span className="h-1.5 w-1.5 rounded-full bg-amber-400" />
                      Fallback <code className="font-mono">gh</code> do Node
                    </span>
                  )}
                </div>

                <p className="text-[11px] leading-relaxed text-zinc-400">
                  Usado para clone/push de repositórios privados e abertura de PRs. Nodes Dell com{' '}
                  <code className="font-mono text-zinc-300">gh</code> logado também funcionam automaticamente como fallback.
                </p>

                {providerError.github && (
                  <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
                    {providerError.github}
                  </div>
                )}
                {providerNotice.github && (
                  <div className="flex items-center gap-2 rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">
                    <CheckCircle2 className="h-3.5 w-3.5 shrink-0 text-emerald-400" />
                    <span>{providerNotice.github}</span>
                  </div>
                )}

                <div className="relative">
                  <input
                    id="github-token-input"
                    type={showGithubToken ? 'text' : 'password'}
                    value={githubTokenInput}
                    onChange={(e) => setGithubTokenInput(e.target.value)}
                    placeholder="ghp_... ou github_pat_..."
                    autoComplete="off"
                    spellCheck={false}
                    aria-label="GitHub Token"
                    className="w-full rounded-lg border border-zinc-800 bg-zinc-950 py-2 pl-3 pr-9 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                  />
                  <button
                    type="button"
                    onClick={() => setShowGithubToken((v) => !v)}
                    className="absolute right-2.5 top-1/2 -translate-y-1/2 text-zinc-500 hover:text-zinc-300"
                    aria-label={showGithubToken ? 'Ocultar token GitHub' : 'Mostrar token GitHub'}
                  >
                    {showGithubToken ? (
                      <EyeOff className="h-3.5 w-3.5" />
                    ) : (
                      <Eye className="h-3.5 w-3.5" />
                    )}
                  </button>
                </div>
              </div>

              <div className="flex flex-wrap items-center justify-end gap-2 pt-1">
                {githubToken && (
                  <button
                    type="button"
                    onClick={() =>
                      void disconnectGlobalProviderSecret(
                        'github',
                        'disconnect-github',
                        githubToken,
                        'Token GitHub removido do cofre global.',
                      )
                    }
                    disabled={busyProviderAction !== null}
                    className="inline-flex items-center gap-1.5 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-1.5 text-xs font-medium text-rose-200 transition hover:bg-rose-500/20 disabled:opacity-50"
                  >
                    {busyProviderAction === 'disconnect-github' ? (
                      <Loader2 className="h-3.5 w-3.5 animate-spin" />
                    ) : (
                      <Unplug className="h-3.5 w-3.5" />
                    )}
                    Desconectar
                  </button>
                )}
                <button
                  type="submit"
                  disabled={busyProviderAction !== null || !githubTokenInput.trim()}
                  className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
                >
                  {busyProviderAction === 'save-github' ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <KeyRound className="h-3.5 w-3.5" />
                  )}
                  {githubToken ? 'Atualizar Token' : 'Salvar Token'}
                </button>
              </div>
            </form>
          </div>
        </section>

        <div className="border-t border-zinc-800/80" />

        {/* BOTTOM: Generic Encrypted Secrets Vault + Push Notification Channels */}
        <div className="grid grid-cols-1 gap-6 xl:grid-cols-2">
          {/* LEFT: Encrypted Secrets Vault */}
          <section className="space-y-4">
            <div className="flex items-center justify-between">
              <h3 className="flex items-center gap-2 text-xs font-semibold uppercase tracking-wider text-zinc-300">
                <Lock className="h-3.5 w-3.5 text-emerald-400" />
                Cofre de Segredos ({secrets.length})
              </h3>
              <span className="rounded-full border border-emerald-500/30 bg-emerald-500/10 px-2 py-0.5 font-mono text-[10px] text-emerald-300">
                AES-256-GCM • write-only
              </span>
            </div>

            <div className="flex items-start gap-2.5 rounded-xl border border-zinc-800/90 bg-[#0d0e12] px-3.5 py-2.5 text-[11px] text-zinc-400">
              <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0 text-amber-400" />
              <span>
                Os valores são criptografados em repouso, nunca são exibidos novamente pela API e são injetados apenas em runtime (nunca em Golden Snapshots).
              </span>
            </div>

            {/* Add Secret Form */}
            <form
              onSubmit={handleAddSecret}
              className="rounded-xl border border-zinc-800 bg-[#0d0e12] p-4 space-y-3"
            >
              {secretError && (
                <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
                  {secretError}
                </div>
              )}

              <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                <div>
                  <label className="mb-1 block text-[11px] font-medium text-zinc-400">Escopo</label>
                  <div className="grid grid-cols-2 gap-1 rounded-lg border border-zinc-800 bg-zinc-950 p-1">
                    <button
                      type="button"
                      onClick={() => setScope('global')}
                      className={`rounded-md py-1 text-xs font-medium transition ${
                        scope === 'global'
                          ? 'bg-emerald-500/15 text-emerald-300 ring-1 ring-emerald-500/40'
                          : 'text-zinc-400 hover:text-zinc-200'
                      }`}
                    >
                      Global
                    </button>
                    <button
                      type="button"
                      onClick={() => setScope('project')}
                      className={`rounded-md py-1 text-xs font-medium transition ${
                        scope === 'project'
                          ? 'bg-sky-500/15 text-sky-300 ring-1 ring-sky-500/40'
                          : 'text-zinc-400 hover:text-zinc-200'
                      }`}
                    >
                      Projeto
                    </button>
                  </div>
                </div>

                {scope === 'project' ? (
                  <div>
                    <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                      Projeto Alvo
                    </label>
                    <select
                      value={secretProjectId}
                      onChange={(e) => setSecretProjectId(e.target.value)}
                      className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-2 text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
                    >
                      <option value="">Selecione um projeto…</option>
                      {projects.map((p) => (
                        <option key={p.id} value={p.id}>
                          {p.name}
                        </option>
                      ))}
                    </select>
                  </div>
                ) : (
                  <div className="flex flex-col justify-end">
                    <div className="flex flex-wrap gap-1">
                      {QUICK_SECRET_KEYS.map((k) => (
                        <button
                          key={k}
                          type="button"
                          onClick={() => setSecretKey(k)}
                          className="rounded border border-zinc-800 bg-zinc-950 px-1.5 py-0.5 font-mono text-[10px] text-zinc-400 hover:border-emerald-500/40 hover:text-emerald-300"
                        >
                          {k}
                        </button>
                      ))}
                    </div>
                  </div>
                )}
              </div>

              <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                <div>
                  <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                    Chave (ENV) *
                  </label>
                  <input
                    type="text"
                    required
                    value={secretKey}
                    onChange={(e) => setSecretKey(e.target.value)}
                    placeholder="ANTHROPIC_API_KEY"
                    autoComplete="off"
                    spellCheck={false}
                    className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                  />
                </div>
                <div>
                  <label className="mb-1 block text-[11px] font-medium text-zinc-400">Valor *</label>
                  <div className="relative">
                    <input
                      type={showSecretValue ? 'text' : 'password'}
                      required
                      value={secretValue}
                      onChange={(e) => setSecretValue(e.target.value)}
                      placeholder="sk-ant-…"
                      autoComplete="off"
                      spellCheck={false}
                      className="w-full rounded-lg border border-zinc-800 bg-zinc-950 py-2 pl-3 pr-8 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                    />
                    <button
                      type="button"
                      onClick={() => setShowSecretValue((v) => !v)}
                      className="absolute right-2 top-1/2 -translate-y-1/2 text-zinc-500 hover:text-zinc-300"
                      aria-label={showSecretValue ? 'Ocultar valor' : 'Mostrar valor'}
                    >
                      {showSecretValue ? (
                        <EyeOff className="h-3.5 w-3.5" />
                      ) : (
                        <Eye className="h-3.5 w-3.5" />
                      )}
                    </button>
                  </div>
                </div>
              </div>

              <div className="flex justify-end">
                <button
                  type="submit"
                  disabled={savingSecret}
                  className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
                >
                  {savingSecret ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <Plus className="h-3.5 w-3.5 stroke-[2.5]" />
                  )}
                  Salvar no Cofre
                </button>
              </div>
            </form>

            {/* Secrets List (metadata only) */}
            <div className="space-y-2">
              {secrets.length === 0 ? (
                <div className="rounded-xl border border-dashed border-zinc-800 bg-[#0c0d10] px-4 py-8 text-center text-xs text-zinc-500">
                  Nenhum segredo armazenado no cofre.
                </div>
              ) : (
                secrets.map((sec) => {
                  const proj = sec.project_id ? projectMap.get(sec.project_id) : undefined;
                  const providerOwner =
                    sec.scope === 'global' ? PROVIDER_SECRET_LABELS[sec.key] : undefined;
                  return (
                    <div
                      key={sec.id}
                      className="flex items-center justify-between gap-3 rounded-xl border border-zinc-800/90 bg-[#0d0e12] px-3.5 py-2.5"
                    >
                      <div className="flex items-center gap-2.5 min-w-0">
                        <KeyRound
                          className={`h-3.5 w-3.5 shrink-0 ${
                            providerOwner ? 'text-violet-400' : 'text-emerald-400'
                          }`}
                        />
                        <div className="min-w-0">
                          <div className="flex flex-wrap items-center gap-2">
                            <span className="truncate font-mono text-xs font-semibold text-zinc-100">
                              {sec.key}
                            </span>
                            <span
                              className={`rounded-full border px-2 py-0.2 text-[10px] font-medium ${
                                sec.scope === 'global'
                                  ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-300'
                                  : 'border-sky-500/30 bg-sky-500/10 text-sky-300'
                              }`}
                            >
                              {sec.scope === 'global' ? 'global' : proj?.name || sec.project_id}
                            </span>
                            {providerOwner && (
                              <span
                                className="rounded-full border border-violet-500/35 bg-violet-500/12 px-2 py-0.2 text-[10px] font-medium text-violet-300"
                                title={`Gerenciado pelo card Provedor: ${providerOwner}`}
                              >
                                Provedor · {providerOwner}
                              </span>
                            )}
                          </div>
                          <div className="mt-0.5 font-mono text-[10px] text-zinc-500">
                            •••••••••••• • atualizado {formatRelativeTime(sec.updated_at, nowMs)}
                          </div>
                        </div>
                      </div>

                      <button
                        type="button"
                        onClick={() => void handleDeleteSecret(sec.id)}
                        disabled={deletingSecretId === sec.id}
                        className="rounded-md border border-zinc-800 bg-zinc-900 p-1.5 text-zinc-400 transition hover:border-rose-500/40 hover:text-rose-300 disabled:opacity-50"
                        aria-label={`Remover segredo ${sec.key}`}
                      >
                        {deletingSecretId === sec.id ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        ) : (
                          <Trash2 className="h-3.5 w-3.5" />
                        )}
                      </button>
                    </div>
                  );
                })
              )}
            </div>
          </section>

          {/* RIGHT: Push Notification Channels */}
          <section className="space-y-4">
            <div className="flex items-center justify-between">
              <h3 className="flex items-center gap-2 text-xs font-semibold uppercase tracking-wider text-zinc-300">
                <Bell className="h-3.5 w-3.5 text-amber-400" />
                Canais de Notificação ({notifications.length})
              </h3>
              <span className="font-mono text-[10px] text-zinc-500">
                Telegram • Discord • Slack • Webhook
              </span>
            </div>

            {/* Add Notification Channel Form */}
            <form
              onSubmit={handleAddNotification}
              className="rounded-xl border border-zinc-800 bg-[#0d0e12] p-4 space-y-3"
            >
              {chanError && (
                <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
                  {chanError}
                </div>
              )}

              <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                <div>
                  <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                    Nome do Canal *
                  </label>
                  <input
                    type="text"
                    required
                    value={chanName}
                    onChange={(e) => setChanName(e.target.value)}
                    placeholder="Ex: Telegram Pessoal"
                    className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                  />
                </div>
                <div>
                  <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                    Provedor
                  </label>
                  <select
                    value={chanKind}
                    onChange={(e) => setChanKind(e.target.value as NotificationKind)}
                    className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
                  >
                    <option value="telegram">Telegram</option>
                    <option value="discord">Discord</option>
                    <option value="slack">Slack</option>
                    <option value="webhook">Webhook Genérico</option>
                  </select>
                </div>
              </div>

              {chanKind === 'telegram' ? (
                <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                  <div>
                    <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                      Bot Token *
                    </label>
                    <input
                      type="password"
                      required
                      value={tgToken}
                      onChange={(e) => setTgToken(e.target.value)}
                      placeholder="123456:ABC-DEF..."
                      className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                    />
                  </div>
                  <div>
                    <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                      Chat ID *
                    </label>
                    <input
                      type="text"
                      required
                      value={tgChatId}
                      onChange={(e) => setTgChatId(e.target.value)}
                      placeholder="987654321"
                      className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                    />
                  </div>
                </div>
              ) : (
                <div className="space-y-2.5">
                  <div>
                    <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                      {chanKind === 'webhook' ? 'URL de Destino *' : 'Webhook URL *'}
                    </label>
                    <input
                      type="url"
                      required
                      value={webhookUrl}
                      onChange={(e) => setWebhookUrl(e.target.value)}
                      placeholder="https://..."
                      className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                    />
                  </div>
                  {chanKind === 'webhook' && (
                    <div>
                      <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                        HMAC-SHA256 Secret (opcional — <code className="font-mono">X-Litchi-Signature-256</code>)
                      </label>
                      <input
                        type="password"
                        value={webhookHeader}
                        onChange={(e) => setWebhookHeader(e.target.value)}
                        placeholder="Opcional — assina payload com HMAC-SHA256"
                        className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                      />
                    </div>
                  )}
                </div>
              )}

              {/* Event Checkboxes */}
              <div>
                <span className="mb-1.5 block text-[11px] font-medium text-zinc-400">
                  Notificar nos eventos:
                </span>
                <div className="flex flex-wrap gap-2">
                  {NOTIFICATION_EVENTS.map((ev) => {
                    const checked = selectedEvents.includes(ev.id);
                    return (
                      <label
                        key={ev.id}
                        className={`inline-flex cursor-pointer items-center gap-1.5 rounded-lg border px-2.5 py-1 text-[11px] font-medium transition ${
                          checked
                            ? 'border-emerald-500/40 bg-emerald-500/12 text-emerald-200'
                            : 'border-zinc-800 bg-zinc-950 text-zinc-400 hover:border-zinc-700'
                        }`}
                      >
                        <input
                          type="checkbox"
                          checked={checked}
                          onChange={() => toggleEvent(ev.id)}
                          className="h-3 w-3 accent-emerald-500"
                        />
                        {ev.label}
                      </label>
                    );
                  })}
                </div>
              </div>

              <div className="flex justify-end">
                <button
                  type="submit"
                  disabled={savingChan}
                  className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
                >
                  {savingChan ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <Plus className="h-3.5 w-3.5 stroke-[2.5]" />
                  )}
                  Adicionar Canal
                </button>
              </div>
            </form>

            {/* Channels List */}
            <div className="space-y-2">
              {notifications.length === 0 ? (
                <div className="rounded-xl border border-dashed border-zinc-800 bg-[#0c0d10] px-4 py-8 text-center text-xs text-zinc-500">
                  Nenhum canal de notificação push configurado.
                </div>
              ) : (
                notifications.map((chan) => (
                  <div
                    key={chan.id}
                    className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-zinc-800/90 bg-[#0d0e12] px-3.5 py-3"
                  >
                    <div className="min-w-0 space-y-1.5">
                      <div className="flex items-center gap-2">
                        <Globe className="h-3.5 w-3.5 shrink-0 text-amber-400" />
                        <span className="truncate text-xs font-semibold text-zinc-100">
                          {chan.name}
                        </span>
                        <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 font-mono text-[10px] uppercase text-zinc-300">
                          {chan.kind}
                        </span>
                      </div>
                      <div className="flex flex-wrap gap-1">
                        {(chan.events || []).map((ev) => (
                          <span
                            key={ev}
                            className="rounded bg-zinc-900 px-1.5 py-0.5 font-mono text-[10px] text-zinc-400"
                          >
                            {ev}
                          </span>
                        ))}
                      </div>
                    </div>

                    <div className="flex items-center gap-1.5">
                      <button
                        type="button"
                        onClick={() => void handleTestNotification(chan.id)}
                        disabled={testingChanId === chan.id}
                        className="inline-flex items-center gap-1 rounded-md border border-zinc-700 bg-zinc-900 px-2.5 py-1 text-[11px] font-medium text-zinc-200 transition hover:border-emerald-500/40 hover:text-emerald-300 disabled:opacity-50"
                      >
                        {testingChanId === chan.id ? (
                          <Loader2 className="h-3 w-3 animate-spin" />
                        ) : testedOkId === chan.id ? (
                          <CheckCircle2 className="h-3 w-3 text-emerald-400" />
                        ) : (
                          <Send className="h-3 w-3" />
                        )}
                        {testedOkId === chan.id ? 'Enviado!' : 'Testar'}
                      </button>

                      <button
                        type="button"
                        onClick={() => void handleDeleteNotification(chan.id)}
                        disabled={deletingChanId === chan.id}
                        className="rounded-md border border-zinc-800 bg-zinc-900 p-1.5 text-zinc-400 transition hover:border-rose-500/40 hover:text-rose-300 disabled:opacity-50"
                        aria-label={`Remover canal ${chan.name}`}
                      >
                        {deletingChanId === chan.id ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        ) : (
                          <Trash2 className="h-3.5 w-3.5" />
                        )}
                      </button>
                    </div>
                  </div>
                ))
              )}
            </div>
          </section>
        </div>
      </div>
    </div>
  );
}
