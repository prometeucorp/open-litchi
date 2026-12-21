import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type FormEvent,
  type ReactNode,
} from 'react';
import {
  CheckCircle2,
  Cpu,
  Eye,
  EyeOff,
  GitCommitHorizontal,
  Github,
  KeyRound,
  RotateCcw,
  ShieldCheck,
  Sparkles,
  Terminal,
  Trash2,
  Zap,
} from 'lucide-react';
import { formatRelativeTime } from '../../shared/lib/format';
import {
  PROVIDER_SECRET_KEY_SET,
  sanitizeProviderToken,
  validateJsonObjectSecret,
  type ProviderSecretKey,
} from '../../shared/lib/secrets';
import {
  Badge,
  Button,
  CopyButton,
  Disclosure,
  Drawer,
  Field,
  Input,
  StatusDot,
  Tabs,
  Textarea,
  type BadgeTone,
  type StatusTone,
} from '../../shared/components/ui';
import { getGitIdentity, updateGitIdentity } from '../api';
import type {
  CreateSecretRequest,
  GitIdentitySettings,
  GitIdentitySource,
  GitSigningSource,
  SecretMeta,
  UpdateGitIdentityRequest,
} from '../types';

type CredentialId = 'github' | 'claude' | 'openai' | 'antigravity' | 'typesafe';
type ClaudeAuthMode = 'oauth' | 'api_key';
type CodexAuthMode = 'oauth_json' | 'api_key';
type AntigravityAuthMode = 'gemini_api_key' | 'cloud_adc';

export interface CredentialsTabProps {
  secrets: SecretMeta[];
  nowMs: number;
  onCreateSecret: (req: CreateSecretRequest) => Promise<void>;
  onDeleteSecret: (id: string) => Promise<void>;
  onRefreshSecrets?: () => void | Promise<void>;
}

const GIT_IDENTITY_SOURCE_META: Record<
  GitIdentitySource,
  { label: string; tone: BadgeTone }
> = {
  local_git: { label: 'Auto-detected from local Git', tone: 'success' },
  github: { label: 'Auto-detected from GitHub', tone: 'success' },
  vault: { label: 'Custom override', tone: 'info' },
  default: { label: 'Default fallback', tone: 'neutral' },
};

const GIT_SIGNING_SOURCE_META: Partial<
  Record<GitSigningSource, { label: string; tone: BadgeTone }>
> = {
  local_git: { label: 'Auto-detected from local Git', tone: 'success' },
  vault: { label: 'Vault SSH signing key', tone: 'info' },
};

function formatEffectiveGitIdentity(identity: GitIdentitySettings | null): string {
  if (!identity) return '';
  const name = (identity.effective_name || '').trim();
  const email = (identity.effective_email || '').trim();
  if (name && email) return `${name} <${email}>`;
  if (name) return name;
  if (email) return `<${email}>`;
  return 'Not configured';
}

const CLAUDE_SETUP_CMD = 'claude setup-token';
const CODEX_AUTH_PATH = '~/.codex/auth.json';

const DRAWER_META: Record<CredentialId, { title: string; description: string }> = {
  github: {
    title: 'GitHub',
    description: 'Clone private repositories in environments and Golden Snapshots (never baked into disk).',
  },
  claude: {
    title: 'Claude Code',
    description: 'Runtime Vault credentials for interactive SSH sessions and autonomous runs.',
  },
  openai: {
    title: 'OpenAI Codex',
    description: 'Choose between your ChatGPT Plus/Pro subscription (auth.json) or an OpenAI API key.',
  },
  antigravity: {
    title: 'Google Antigravity',
    description: 'Optional headless Gemini or Google Cloud ADC credentials injected at runtime.',
  },
  typesafe: {
    title: 'TypeSafe Jev',
    description:
      'System-1 neural classifier API key (/v1/systemone) for fast, calibrated Brain circuit triage.',
  },
};

export function CredentialsTab({
  secrets,
  nowMs,
  onCreateSecret,
  onDeleteSecret,
  onRefreshSecrets,
}: CredentialsTabProps) {
  const [gitIdentity, setGitIdentity] = useState<GitIdentitySettings | null>(null);
  const [gitLoading, setGitLoading] = useState(true);
  const [authorNameInput, setAuthorNameInput] = useState('');
  const [authorEmailInput, setAuthorEmailInput] = useState('');
  const [sshSigningKeyInput, setSshSigningKeyInput] = useState('');
  const [gitAction, setGitAction] = useState<'save' | 'reset' | 'clear_signing' | null>(null);
  const [gitError, setGitError] = useState<string | null>(null);
  const [gitNotice, setGitNotice] = useState<string | null>(null);
  const identityDirtyRef = useRef(false);

  const [activeId, setActiveId] = useState<CredentialId | null>(null);
  const [claudeMode, setClaudeMode] = useState<ClaudeAuthMode>('oauth');
  const [codexMode, setCodexMode] = useState<CodexAuthMode>('oauth_json');
  const [antigravityMode, setAntigravityMode] = useState<AntigravityAuthMode>('gemini_api_key');

  const [tokenInput, setTokenInput] = useState('');
  const [showToken, setShowToken] = useState(false);

  const [codexAuthJsonInput, setCodexAuthJsonInput] = useState('');
  const [adcJsonInput, setAdcJsonInput] = useState('');
  const [adcQuotaProjectInput, setAdcQuotaProjectInput] = useState('');
  const [adcLocationInput, setAdcLocationInput] = useState('');

  const [busyAction, setBusyAction] = useState<'save' | 'remove' | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  const providerSecrets = useMemo(() => {
    const map: Partial<Record<ProviderSecretKey, SecretMeta>> = {};
    for (const sec of secrets) {
      if (sec.scope === 'global' && PROVIDER_SECRET_KEY_SET.has(sec.key)) {
        map[sec.key as ProviderSecretKey] = sec;
      }
    }
    return {
      githubToken: map.GITHUB_TOKEN,
      gitUserName: map.GIT_USER_NAME,
      gitUserEmail: map.GIT_USER_EMAIL,
      gitSshSigningKey: map.GIT_SSH_SIGNING_KEY,
      claudeOAuth: map.CLAUDE_CODE_OAUTH_TOKEN,
      anthropicApiKey: map.ANTHROPIC_API_KEY,
      codexAuthJson: map.CODEX_AUTH_JSON,
      openaiApiKey: map.OPENAI_API_KEY,
      geminiApiKey: map.GEMINI_API_KEY,
      googleAdcJson: map.GOOGLE_APPLICATION_CREDENTIALS_JSON,
      googleQuotaProject: map.GOOGLE_CLOUD_QUOTA_PROJECT,
      googleCloudLocation: map.GOOGLE_CLOUD_LOCATION,
      typesafeApiKey: map.TYPESAFE_API_KEY,
    };
  }, [secrets]);

  const applyIdentityToInputs = useCallback((data: GitIdentitySettings) => {
    const prefillFromEffective = data.source !== 'default';
    setAuthorNameInput(
      data.configured_name || (prefillFromEffective ? data.effective_name : ''),
    );
    setAuthorEmailInput(
      data.configured_email || (prefillFromEffective ? data.effective_email : ''),
    );
    identityDirtyRef.current = false;
  }, []);

  const gitSecretSignature = `${providerSecrets.githubToken?.updated_at ?? ''}|${
    providerSecrets.gitUserName?.updated_at ?? ''
  }|${providerSecrets.gitUserEmail?.updated_at ?? ''}|${
    providerSecrets.gitSshSigningKey?.updated_at ?? ''
  }`;

  useEffect(() => {
    let cancelled = false;
    setGitLoading(true);
    getGitIdentity()
      .then((data) => {
        if (cancelled || !data) return;
        setGitIdentity(data);
        setGitError(null);
        if (!identityDirtyRef.current) {
          applyIdentityToInputs(data);
        }
      })
      .catch((err) => {
        if (cancelled) return;
        setGitError(
          err instanceof Error ? err.message : 'Failed to load Git commit identity.',
        );
      })
      .finally(() => {
        if (!cancelled) {
          setGitLoading(false);
        }
      });
    return () => {
      cancelled = true;
    };
  }, [gitSecretSignature, applyIdentityToInputs]);

  const hasCustomGitOverride = Boolean(
    gitIdentity &&
      (gitIdentity.source === 'vault' ||
        Boolean(gitIdentity.configured_name?.trim()) ||
        Boolean(gitIdentity.configured_email?.trim())),
  );

  const trimmedAuthorName = authorNameInput.trim();
  const trimmedAuthorEmail = authorEmailInput.trim();
  const trimmedSigningKey = sshSigningKeyInput.trim();
  const hasSigningKeyInput = Boolean(trimmedSigningKey);
  const hasAnyAuthorInput = Boolean(trimmedAuthorName || trimmedAuthorEmail);
  const matchesConfiguredIdentity = Boolean(
    gitIdentity &&
      trimmedAuthorName === (gitIdentity.configured_name || '').trim() &&
      trimmedAuthorEmail === (gitIdentity.configured_email || '').trim(),
  );
  const canSaveAuthorIdentity =
    !matchesConfiguredIdentity && (hasAnyAuthorInput || hasCustomGitOverride);
  const canSaveGitIdentity =
    !gitLoading &&
    gitAction === null &&
    (canSaveAuthorIdentity || hasSigningKeyInput);

  const handleSaveGitIdentity = async (e: FormEvent) => {
    e.preventDefault();
    if (
      hasSigningKeyInput &&
      /^(ssh-(ed25519|rsa)|ecdsa-sha2-|sk-ssh-)/i.test(trimmedSigningKey)
    ) {
      setGitError(
        'Paste an unencrypted OpenSSH private key (-----BEGIN OPENSSH PRIVATE KEY-----), not a .pub public key.',
      );
      setGitNotice(null);
      return;
    }

    const shouldUpdateAuthor = identityDirtyRef.current || !hasSigningKeyInput;
    const nameToSave = shouldUpdateAuthor
      ? trimmedAuthorName
      : (gitIdentity?.configured_name || '').trim();
    const emailToSave = shouldUpdateAuthor
      ? trimmedAuthorEmail
      : (gitIdentity?.configured_email || '').trim();

    if (emailToSave && !emailToSave.includes('@')) {
      setGitError('Enter a valid author email address.');
      setGitNotice(null);
      return;
    }

    const payload: UpdateGitIdentityRequest = {
      name: nameToSave,
      email: emailToSave,
    };
    if (hasSigningKeyInput) {
      payload.ssh_signing_key = `${trimmedSigningKey}\n`;
    }

    setGitAction('save');
    setGitError(null);
    setGitNotice(null);
    try {
      const updated = await updateGitIdentity(payload);
      setGitIdentity(updated);
      applyIdentityToInputs(updated);
      if (hasSigningKeyInput) {
        setSshSigningKeyInput('');
      }
      if (hasSigningKeyInput && shouldUpdateAuthor && identityDirtyRef.current) {
        setGitNotice('Custom Git commit identity and SSH signing key saved.');
      } else if (hasSigningKeyInput) {
        setGitNotice('Custom SSH signing key saved for Verified commits.');
      } else {
        setGitNotice(
          nameToSave || emailToSave
            ? 'Custom Git commit identity saved.'
            : 'Reverted to auto-detected Git commit identity.',
        );
      }
      void onRefreshSecrets?.();
    } catch (err) {
      setGitError(
        err instanceof Error ? err.message : 'Failed to save Git commit identity.',
      );
    } finally {
      setGitAction(null);
    }
  };

  const handleClearSigningKey = async () => {
    setGitAction('clear_signing');
    setGitError(null);
    setGitNotice(null);
    try {
      const updated = await updateGitIdentity({
        name: (gitIdentity?.configured_name || '').trim(),
        email: (gitIdentity?.configured_email || '').trim(),
        ssh_signing_key: '',
      });
      setGitIdentity(updated);
      setSshSigningKeyInput('');
      if (!identityDirtyRef.current) {
        applyIdentityToInputs(updated);
      }
      setGitNotice(
        updated.signing_enabled && updated.signing_source === 'local_git'
          ? 'Cleared custom SSH signing key. Reverted to local Git SSH signing key.'
          : 'Cleared custom SSH signing key.',
      );
      void onRefreshSecrets?.();
    } catch (err) {
      setGitError(
        err instanceof Error ? err.message : 'Failed to clear custom SSH signing key.',
      );
    } finally {
      setGitAction(null);
    }
  };

  const handleResetGitIdentity = async () => {
    setGitAction('reset');
    setGitError(null);
    setGitNotice(null);
    try {
      const updated = await updateGitIdentity({ name: '', email: '' });
      setGitIdentity(updated);
      applyIdentityToInputs(updated);
      setGitNotice('Reverted to auto-detected Git commit identity.');
      void onRefreshSecrets?.();
    } catch (err) {
      setGitError(
        err instanceof Error ? err.message : 'Failed to reset Git commit identity.',
      );
    } finally {
      setGitAction(null);
    }
  };

  const gitSourceMeta = gitIdentity
    ? GIT_IDENTITY_SOURCE_META[gitIdentity.source] ?? GIT_IDENTITY_SOURCE_META.default
    : null;

  const isCommitSigningEnabled = Boolean(gitIdentity?.signing_enabled);
  const hasVaultSigningKey = gitIdentity?.signing_source === 'vault';
  const gitSigningSourceMeta =
    isCommitSigningEnabled && gitIdentity?.signing_source
      ? GIT_SIGNING_SOURCE_META[gitIdentity.signing_source] ?? null
      : null;

  const resetFormFields = () => {
    setTokenInput('');
    setShowToken(false);
    setCodexAuthJsonInput('');
    setAdcJsonInput('');
    setAdcQuotaProjectInput('');
    setAdcLocationInput('');
    setError(null);
    setNotice(null);
  };

  const openCredential = (id: CredentialId) => {
    resetFormFields();
    if (id === 'claude') {
      setClaudeMode(
        !providerSecrets.claudeOAuth && providerSecrets.anthropicApiKey ? 'api_key' : 'oauth',
      );
    } else if (id === 'openai') {
      setCodexMode(
        !providerSecrets.codexAuthJson && providerSecrets.openaiApiKey ? 'api_key' : 'oauth_json',
      );
    } else if (id === 'antigravity') {
      setAntigravityMode(
        !providerSecrets.geminiApiKey && providerSecrets.googleAdcJson
          ? 'cloud_adc'
          : 'gemini_api_key',
      );
    }
    setActiveId(id);
  };

  const closeDrawer = () => {
    if (busyAction !== null) return;
    setActiveId(null);
    resetFormFields();
  };

  const clearTransientInputs = () => {
    setTokenInput('');
    setCodexAuthJsonInput('');
    setShowToken(false);
    setError(null);
    setNotice(null);
  };

  const saveSingleToken = async (key: string, successText: string) => {
    const clean = sanitizeProviderToken(key, tokenInput);
    if (!clean) {
      setError('Enter a valid token or key before saving.');
      return;
    }
    setBusyAction('save');
    setError(null);
    setNotice(null);
    try {
      await onCreateSecret({ scope: 'global', key, value: clean });
      setTokenInput('');
      setShowToken(false);
      setNotice(successText);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to save credential.');
    } finally {
      setBusyAction(null);
    }
  };

  const saveCodexAuthJson = async (e: FormEvent) => {
    e.preventDefault();
    const check = validateJsonObjectSecret(
      codexAuthJsonInput,
      'Paste the contents of ~/.codex/auth.json before saving.',
    );
    if (!check.ok) {
      setError(check.error);
      return;
    }
    setBusyAction('save');
    setError(null);
    setNotice(null);
    try {
      await onCreateSecret({ scope: 'global', key: 'CODEX_AUTH_JSON', value: check.value });
      setCodexAuthJsonInput('');
      setNotice('Codex subscription credentials saved (injected into /run/litchi/codex/auth.json).');
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to save Codex auth.json.');
    } finally {
      setBusyAction(null);
    }
  };

  const removeSecrets = async (targets: Array<SecretMeta | undefined>, successText: string) => {
    const existing = targets.filter((s): s is SecretMeta => Boolean(s));
    if (existing.length === 0) return;
    setBusyAction('remove');
    setError(null);
    setNotice(null);
    try {
      for (const sec of existing) {
        await onDeleteSecret(sec.id);
      }
      setNotice(successText);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to remove credential.');
    } finally {
      setBusyAction(null);
    }
  };

  const handleSaveAdc = async (e: FormEvent) => {
    e.preventDefault();
    const rawJson = adcJsonInput.trim();
    const quotaProject = adcQuotaProjectInput.trim();
    const location = adcLocationInput.trim();

    let validatedJson: string | null = null;
    if (rawJson) {
      const check = validateJsonObjectSecret(
        rawJson,
        'Paste the Google Cloud ADC JSON before saving.',
      );
      if (!check.ok) {
        setError(check.error);
        return;
      }
      validatedJson = check.value;
    } else if (!providerSecrets.googleAdcJson) {
      setError('Paste the Google Cloud ADC JSON before saving.');
      return;
    } else if (!quotaProject && !location) {
      setError('Paste a new JSON file or fill in an optional field to update.');
      return;
    }

    setBusyAction('save');
    setError(null);
    setNotice(null);
    try {
      if (validatedJson) {
        await onCreateSecret({
          scope: 'global',
          key: 'GOOGLE_APPLICATION_CREDENTIALS_JSON',
          value: validatedJson,
        });
      }
      if (quotaProject) {
        await onCreateSecret({
          scope: 'global',
          key: 'GOOGLE_CLOUD_QUOTA_PROJECT',
          value: quotaProject,
        });
      }
      if (location) {
        await onCreateSecret({
          scope: 'global',
          key: 'GOOGLE_CLOUD_LOCATION',
          value: location,
        });
      }
      setAdcJsonInput('');
      setAdcQuotaProjectInput('');
      setAdcLocationInput('');
      setNotice('Google Cloud ADC credentials saved.');
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to save Google Cloud ADC credentials.');
    } finally {
      setBusyAction(null);
    }
  };

  const rows: Array<{
    id: CredentialId;
    name: string;
    description: string;
    icon: ReactNode;
    statusTone: StatusTone;
    statusText: string;
  }> = [
    {
      id: 'github',
      name: 'GitHub',
      description: 'Clone private repositories in environments & Golden Snapshots',
      icon: <Github className="h-4 w-4" />,
      statusTone: providerSecrets.githubToken ? 'success' : 'neutral',
      statusText: providerSecrets.githubToken ? 'Connected' : 'Not configured',
    },
    {
      id: 'claude',
      name: 'Claude Code',
      description: 'Subscription OAuth or Anthropic API key (SSH & autonomous)',
      icon: <Terminal className="h-4 w-4" />,
      statusTone:
        providerSecrets.claudeOAuth || providerSecrets.anthropicApiKey ? 'success' : 'neutral',
      statusText: providerSecrets.claudeOAuth
        ? 'Connected · Subscription'
        : providerSecrets.anthropicApiKey
          ? 'Connected · API Key'
          : 'Not configured',
    },
    {
      id: 'openai',
      name: 'OpenAI Codex',
      description: 'ChatGPT Plus/Pro auth.json or OpenAI API key (SSH & autonomous)',
      icon: <Cpu className="h-4 w-4" />,
      statusTone:
        providerSecrets.codexAuthJson || providerSecrets.openaiApiKey ? 'success' : 'neutral',
      statusText: providerSecrets.codexAuthJson
        ? 'Connected · Subscription'
        : providerSecrets.openaiApiKey
          ? 'Connected · API Key'
          : 'Not configured',
    },
    {
      id: 'antigravity',
      name: 'Google Antigravity',
      description: 'Gemini API key or Google Cloud ADC credentials',
      icon: <Sparkles className="h-4 w-4" />,
      statusTone:
        providerSecrets.geminiApiKey || providerSecrets.googleAdcJson ? 'success' : 'info',
      statusText: providerSecrets.geminiApiKey
        ? 'Connected · Gemini API'
        : providerSecrets.googleAdcJson
          ? 'Connected · Cloud ADC'
          : 'Sign in interactively',
    },
    {
      id: 'typesafe',
      name: 'TypeSafe Jev',
      description: 'System-1 classifier API key (/v1/systemone) for Brain circuits',
      icon: <Zap className="h-4 w-4" />,
      statusTone: providerSecrets.typesafeApiKey ? 'success' : 'neutral',
      statusText: providerSecrets.typesafeApiKey ? 'Connected · API Key' : 'Not configured',
    },
  ];

  const hasAdcConfig = Boolean(
    providerSecrets.googleAdcJson ||
      providerSecrets.googleQuotaProject ||
      providerSecrets.googleCloudLocation,
  );

  const canSaveAdc =
    busyAction === null &&
    (Boolean(adcJsonInput.trim()) ||
      (Boolean(providerSecrets.googleAdcJson) &&
        (Boolean(adcQuotaProjectInput.trim()) || Boolean(adcLocationInput.trim()))));

  const renderSavedBanner = (meta: SecretMeta | undefined, label: string) =>
    meta ? (
      <div className="flex items-center justify-between gap-2 rounded-lg border border-line-subtle bg-rail/60 px-3 py-2 text-[12px]">
        <span className="inline-flex items-center gap-2 font-medium text-ink">
          <StatusDot tone="success" size="sm" />
          {label}
        </span>
        <span className="font-mono text-[11px] text-ink-muted tabular-nums">
          Updated {formatRelativeTime(meta.updated_at, nowMs)}
        </span>
      </div>
    ) : null;

  const renderSingleTokenForm = (opts: {
    inputId: string;
    secretKey: string;
    existing: SecretMeta | undefined;
    savedLabel: string;
    fieldLabel: string;
    placeholder: string;
    hint?: ReactNode;
    beforeField?: ReactNode;
    saveSuccessText: string;
    removeSuccessText: string;
    noun: 'token' | 'key';
  }) => (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        void saveSingleToken(opts.secretKey, opts.saveSuccessText);
      }}
      className="space-y-4"
    >
      {renderSavedBanner(opts.existing, opts.savedLabel)}
      {opts.beforeField}

      <Field label={opts.fieldLabel} htmlFor={opts.inputId} hint={opts.hint}>
        <div className="relative">
          <Input
            id={opts.inputId}
            type={showToken ? 'text' : 'password'}
            mono
            value={tokenInput}
            onChange={(e) => {
              setTokenInput(e.target.value);
              if (error) setError(null);
            }}
            placeholder={opts.placeholder}
            autoComplete="off"
            spellCheck={false}
            className="pr-9"
          />
          <button
            type="button"
            onClick={() => setShowToken((v) => !v)}
            className="absolute inset-y-0 right-1.5 my-auto flex h-7 w-7 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
            aria-label={showToken ? 'Hide value' : 'Show value'}
          >
            {showToken ? <EyeOff className="h-3.5 w-3.5" /> : <Eye className="h-3.5 w-3.5" />}
          </button>
        </div>
      </Field>

      <div className="flex items-center justify-between gap-2 pt-2">
        {opts.existing ? (
          <Button
            variant="danger"
            size="sm"
            loading={busyAction === 'remove'}
            disabled={busyAction !== null}
            icon={<Trash2 className="h-3.5 w-3.5" />}
            onClick={() => void removeSecrets([opts.existing], opts.removeSuccessText)}
          >
            Remove
          </Button>
        ) : (
          <span />
        )}
        <Button
          type="submit"
          variant="primary"
          size="sm"
          loading={busyAction === 'save'}
          disabled={busyAction !== null || !tokenInput.trim()}
        >
          {opts.existing ? `Update ${opts.noun}` : `Save ${opts.noun}`}
        </Button>
      </div>
    </form>
  );

  return (
    <div className="space-y-6">
      <section className="space-y-3">
        <div>
          <h2 className="text-[14.5px] font-semibold tracking-tight text-ink">
            Git Commit Identity
          </h2>
          <p className="mt-0.5 text-[12.5px] text-ink-secondary">
            Automatically configured inside every workspace VM and agent run so commits work out of
            the box.
          </p>
        </div>

        <div className="divide-y divide-line-subtle overflow-hidden rounded-xl border border-line bg-surface">
          <div className="flex flex-wrap items-center justify-between gap-3 px-4 py-3.5">
            <div className="flex min-w-0 items-center gap-3">
              <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-line bg-rail text-ink-secondary">
                <GitCommitHorizontal className="h-4 w-4" />
              </div>
              <div className="min-w-0">
                <div className="text-[12px] font-medium text-ink-secondary">Effective Identity</div>
                <div className="truncate font-mono text-[13px] font-medium text-ink">
                  {gitLoading && !gitIdentity
                    ? 'Detecting Git identity…'
                    : formatEffectiveGitIdentity(gitIdentity)}
                </div>
              </div>
            </div>

            {gitSourceMeta && (
              <Badge tone={gitSourceMeta.tone} dot>
                {gitSourceMeta.label}
              </Badge>
            )}
          </div>

          <div className="flex flex-wrap items-center justify-between gap-3 px-4 py-3.5">
            <div className="flex min-w-0 items-center gap-3">
              <div
                className={`flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border ${
                  isCommitSigningEnabled
                    ? 'border-status-success/30 bg-status-success-soft text-status-success'
                    : 'border-line bg-rail text-ink-secondary'
                }`}
              >
                {isCommitSigningEnabled ? (
                  <ShieldCheck className="h-4 w-4" />
                ) : (
                  <KeyRound className="h-4 w-4" />
                )}
              </div>
              <div className="min-w-0 space-y-0.5">
                <div className="text-[12px] font-medium text-ink-secondary">Commit Signing</div>
                {gitLoading && !gitIdentity ? (
                  <div className="text-[12.5px] text-ink-muted">
                    Detecting SSH signing key…
                  </div>
                ) : isCommitSigningEnabled ? (
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="inline-flex shrink-0 items-center gap-1 rounded-full border border-status-success/45 bg-status-success-soft px-2 py-0.5 text-[11px] font-semibold leading-tight tracking-tight text-status-success">
                      <ShieldCheck className="h-3 w-3" />
                      Verified
                    </span>
                    <span className="text-[12.5px] font-medium text-ink">SSH Signing Key</span>
                    {gitIdentity?.signing_key_fingerprint && (
                      <code className="truncate rounded border border-line-subtle bg-rail px-1.5 py-0.5 font-mono text-[11.5px] text-ink-secondary">
                        {gitIdentity.signing_key_fingerprint}
                      </code>
                    )}
                  </div>
                ) : (
                  <div className="flex flex-wrap items-center gap-2">
                    <Badge tone="neutral" size="sm">
                      Unsigned commits
                    </Badge>
                    <span className="text-[12px] text-ink-secondary">
                      Configure an unencrypted SSH signing key in local Git (
                      <code className="rounded bg-rail px-1 py-0.5 font-mono text-[11px] text-ink">
                        gpg.format = ssh
                      </code>
                      ) or paste a custom SSH signing key below for GitHub Verified commits.
                    </span>
                  </div>
                )}
              </div>
            </div>

            {isCommitSigningEnabled && (
              <div className="flex flex-wrap items-center gap-2">
                {gitIdentity?.signing_public_key && (
                  <CopyButton
                    value={gitIdentity.signing_public_key}
                    label="Copy public key"
                    copiedLabel="Copied public key"
                    size="xs"
                    variant="ghost"
                    title="Copy SSH public key for GitHub → Settings → SSH Signing Keys"
                  />
                )}
                {gitSigningSourceMeta && (
                  <Badge tone={gitSigningSourceMeta.tone} dot>
                    {gitSigningSourceMeta.label}
                  </Badge>
                )}
              </div>
            )}
          </div>

          <form onSubmit={(e) => void handleSaveGitIdentity(e)} className="space-y-3.5 px-4 py-4">
            {gitError && (
              <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2 text-[12.5px] text-status-danger">
                {gitError}
              </div>
            )}

            {gitNotice && (
              <div className="flex items-center gap-2 rounded-lg border border-status-success/30 bg-status-success-soft px-3 py-2 text-[12.5px] text-status-success">
                <CheckCircle2 className="h-4 w-4 shrink-0" />
                <span>{gitNotice}</span>
              </div>
            )}

            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <Field
                label="Author Name"
                htmlFor="git-author-name"
                labelRight={<code className="font-mono text-[11px] text-ink-muted">user.name</code>}
              >
                <Input
                  id="git-author-name"
                  value={authorNameInput}
                  onChange={(e) => {
                    identityDirtyRef.current = true;
                    setAuthorNameInput(e.target.value);
                    if (gitError) setGitError(null);
                    if (gitNotice) setGitNotice(null);
                  }}
                  placeholder={gitIdentity?.effective_name || 'Your Name'}
                  autoComplete="name"
                  spellCheck={false}
                />
              </Field>

              <Field
                label="Author Email"
                htmlFor="git-author-email"
                labelRight={
                  <code className="font-mono text-[11px] text-ink-muted">user.email</code>
                }
              >
                <Input
                  id="git-author-email"
                  type="email"
                  mono
                  value={authorEmailInput}
                  onChange={(e) => {
                    identityDirtyRef.current = true;
                    setAuthorEmailInput(e.target.value);
                    if (gitError) setGitError(null);
                    if (gitNotice) setGitNotice(null);
                  }}
                  placeholder={
                    gitIdentity?.effective_email || 'you@users.noreply.github.com'
                  }
                  autoComplete="email"
                  spellCheck={false}
                />
              </Field>
            </div>

            <Disclosure
              title={
                hasVaultSigningKey
                  ? 'Override SSH signing key'
                  : 'Custom SSH signing key (optional)'
              }
              summary={
                hasVaultSigningKey
                  ? 'Vault key active'
                  : isCommitSigningEnabled && gitIdentity?.signing_source === 'local_git'
                    ? 'Using local Git key'
                    : 'gpg.format = ssh'
              }
              variant="subtle"
            >
              <div className="space-y-3">
                {hasVaultSigningKey && (
                  <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-line-subtle bg-surface px-3 py-2 text-[12px]">
                    <span className="inline-flex min-w-0 items-center gap-2 text-ink">
                      <StatusDot tone="info" size="sm" />
                      <span className="font-medium">Vault SSH signing key active</span>
                      {gitIdentity?.signing_key_fingerprint && (
                        <code className="truncate font-mono text-[11px] text-ink-muted">
                          ({gitIdentity.signing_key_fingerprint})
                        </code>
                      )}
                    </span>
                    <Button
                      type="button"
                      variant="danger"
                      size="xs"
                      loading={gitAction === 'clear_signing'}
                      disabled={gitAction !== null || gitLoading}
                      icon={<Trash2 className="h-3.5 w-3.5" />}
                      onClick={() => void handleClearSigningKey()}
                    >
                      Clear custom signing key
                    </Button>
                  </div>
                )}

                <Field
                  label="OpenSSH Private Signing Key"
                  htmlFor="git-ssh-signing-key"
                  labelRight={
                    <code className="font-mono text-[11px] text-ink-muted">
                      GIT_SSH_SIGNING_KEY
                    </code>
                  }
                  hint="Unencrypted OpenSSH private key injected into RAM-only tmpfs (/run/litchi/) at runtime — never written to disk or snapshots. Add the matching public key on GitHub under Settings → SSH and GPG keys as a Signing Key."
                >
                  <Textarea
                    id="git-ssh-signing-key"
                    mono
                    rows={5}
                    value={sshSigningKeyInput}
                    onChange={(e) => {
                      setSshSigningKeyInput(e.target.value);
                      if (gitError) setGitError(null);
                      if (gitNotice) setGitNotice(null);
                    }}
                    placeholder={
                      '-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQ...\n-----END OPENSSH PRIVATE KEY-----'
                    }
                    autoComplete="off"
                    spellCheck={false}
                  />
                </Field>
              </div>
            </Disclosure>

            <div className="flex flex-wrap items-center justify-between gap-2 pt-0.5">
              <span className="text-[12px] text-ink-muted">
                {hasCustomGitOverride
                  ? 'Using custom Vault override for git user.name and user.email.'
                  : 'Save an optional custom override or leave automatic detection active.'}
              </span>

              <div className="ml-auto flex items-center gap-2">
                {hasCustomGitOverride && (
                  <Button
                    type="button"
                    variant="secondary"
                    size="sm"
                    loading={gitAction === 'reset'}
                    disabled={gitAction !== null || gitLoading}
                    icon={<RotateCcw className="h-3.5 w-3.5" />}
                    onClick={() => void handleResetGitIdentity()}
                  >
                    Use auto-detected
                  </Button>
                )}

                <Button
                  type="submit"
                  variant="primary"
                  size="sm"
                  loading={gitAction === 'save'}
                  disabled={!canSaveGitIdentity}
                >
                  Save
                </Button>
              </div>
            </div>
          </form>
        </div>
      </section>

      <section className="space-y-3">
        <div>
          <h2 className="text-[14.5px] font-semibold tracking-tight text-ink">
            Git &amp; Runtime Credentials
          </h2>
          <p className="mt-0.5 text-[12.5px] text-ink-secondary">
            Encrypted credentials injected into RAM-only tmpfs (<code className="font-mono text-ink">/run/litchi/</code>)
            at environment boot for Git cloning, interactive SSH workflows, and optional autonomous runs.
          </p>
        </div>

        <div className="divide-y divide-line-subtle overflow-hidden rounded-xl border border-line bg-surface">
        {rows.map((row) => (
          <div
            key={row.id}
            className="flex flex-wrap items-center justify-between gap-4 px-4 py-3.5 transition-colors hover:bg-elevated/35"
          >
            <div className="flex min-w-0 items-center gap-3">
              <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-line bg-rail text-ink-secondary">
                {row.icon}
              </div>
              <div className="min-w-0">
                <div className="text-[13.5px] font-medium text-ink">{row.name}</div>
                <div className="truncate text-[12px] text-ink-secondary">{row.description}</div>
              </div>
            </div>

            <div className="flex items-center gap-4">
              <div className="flex items-center gap-2 text-[12.5px]">
                <StatusDot tone={row.statusTone} size="sm" />
                <span
                  className={
                    row.statusTone === 'success' ? 'font-medium text-ink' : 'text-ink-secondary'
                  }
                >
                  {row.statusText}
                </span>
              </div>
              <Button variant="secondary" size="sm" onClick={() => openCredential(row.id)}>
                Configure
              </Button>
            </div>
          </div>
        ))}
      </div>
      </section>

      <Drawer
        open={activeId !== null}
        onClose={closeDrawer}
        size="md"
        title={activeId ? DRAWER_META[activeId].title : undefined}
        description={activeId ? DRAWER_META[activeId].description : undefined}
      >
        {activeId && (
          <div className="space-y-4">
            {error && (
              <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2 text-[12.5px] text-status-danger">
                {error}
              </div>
            )}

            {notice && (
              <div className="flex items-center gap-2 rounded-lg border border-status-success/30 bg-status-success-soft px-3 py-2 text-[12.5px] text-status-success">
                <CheckCircle2 className="h-4 w-4 shrink-0" />
                <span>{notice}</span>
              </div>
            )}

            {activeId === 'github' &&
              renderSingleTokenForm({
                inputId: 'github-token',
                secretKey: 'GITHUB_TOKEN',
                existing: providerSecrets.githubToken,
                savedLabel: 'GitHub token saved',
                fieldLabel: 'Personal access token',
                placeholder: 'ghp_... or github_pat_...',
                hint: 'Used transiently via GIT_ASKPASS to clone private repos and open PRs — never persisted to .git/config or snapshots.',
                saveSuccessText: 'GitHub token saved.',
                removeSuccessText: 'GitHub token removed.',
                noun: 'token',
              })}

            {activeId === 'typesafe' &&
              renderSingleTokenForm({
                inputId: 'typesafe-api-key',
                secretKey: 'TYPESAFE_API_KEY',
                existing: providerSecrets.typesafeApiKey,
                savedLabel: 'TypeSafe Jev API key saved',
                fieldLabel: 'TypeSafe API key (TYPESAFE_API_KEY)',
                placeholder: 'ts_...',
                hint: 'Used by Brain System-1 Classifier nodes (POST /v1/systemone) for calibrated noul, choice, and score signals.',
                saveSuccessText: 'TypeSafe Jev API key saved.',
                removeSuccessText: 'TypeSafe Jev API key removed.',
                noun: 'key',
              })}

            {activeId === 'claude' && (
              <div className="space-y-4">
                <Tabs
                  variant="segmented"
                  size="sm"
                  ariaLabel="Claude Code authentication method"
                  value={claudeMode}
                  onChange={(next) => {
                    setClaudeMode(next);
                    clearTransientInputs();
                  }}
                  items={[
                    { id: 'oauth', label: 'Subscription (OAuth)' },
                    { id: 'api_key', label: 'API Key' },
                  ]}
                />

                {claudeMode === 'oauth'
                  ? renderSingleTokenForm({
                      inputId: 'claude-oauth-token',
                      secretKey: 'CLAUDE_CODE_OAUTH_TOKEN',
                      existing: providerSecrets.claudeOAuth,
                      savedLabel: 'Subscription token saved',
                      fieldLabel: 'OAuth token',
                      placeholder: 'sk-ant-oat01-...',
                      hint: 'Uses your Claude Max/Pro subscription ($0 API cost). Exported in /run/litchi/env.sh.',
                      beforeField: (
                        <div className="flex items-center justify-between gap-2 rounded-lg border border-line-subtle bg-rail px-3 py-2">
                          <span className="text-[12px] text-ink-secondary">
                            Run{' '}
                            <code className="rounded bg-elevated px-1.5 py-0.5 font-mono text-[11.5px] text-ink">
                              {CLAUDE_SETUP_CMD}
                            </code>{' '}
                            and paste the token below.
                          </span>
                          <CopyButton value={CLAUDE_SETUP_CMD} size="xs" variant="ghost" />
                        </div>
                      ),
                      saveSuccessText: 'Claude Code subscription token saved.',
                      removeSuccessText: 'Subscription token removed.',
                      noun: 'token',
                    })
                  : renderSingleTokenForm({
                      inputId: 'claude-api-key',
                      secretKey: 'ANTHROPIC_API_KEY',
                      existing: providerSecrets.anthropicApiKey,
                      savedLabel: 'Anthropic API key saved',
                      fieldLabel: 'Anthropic API key',
                      placeholder: 'sk-ant-api03-...',
                      hint: 'Used when no subscription token is configured.',
                      saveSuccessText: 'Anthropic API key saved.',
                      removeSuccessText: 'Anthropic API key removed.',
                      noun: 'key',
                    })}
              </div>
            )}

            {activeId === 'openai' && (
              <div className="space-y-4">
                <Tabs
                  variant="segmented"
                  size="sm"
                  ariaLabel="OpenAI Codex authentication method"
                  value={codexMode}
                  onChange={(next) => {
                    setCodexMode(next);
                    clearTransientInputs();
                  }}
                  items={[
                    { id: 'oauth_json', label: 'Subscription (OAuth JSON)' },
                    { id: 'api_key', label: 'API Key' },
                  ]}
                />

                {codexMode === 'oauth_json' ? (
                  <form onSubmit={(e) => void saveCodexAuthJson(e)} className="space-y-4">
                    {renderSavedBanner(
                      providerSecrets.codexAuthJson,
                      'Codex subscription auth.json saved',
                    )}

                    <div className="rounded-lg border border-line-subtle bg-rail/60 px-3 py-2 text-[12px] text-ink-secondary">
                      Run <code className="font-mono text-ink">codex login</code> locally, then
                      paste <code className="font-mono text-ink">{CODEX_AUTH_PATH}</code> below.
                      Materialized at runtime to{' '}
                      <code className="font-mono text-ink">/run/litchi/codex/auth.json</code> (tmpfs)
                      with <code className="font-mono text-ink">CODEX_HOME=/run/litchi/codex</code>.
                    </div>

                    <Field
                      label="CODEX_AUTH_JSON"
                      htmlFor="codex-auth-json"
                      hint="Uses your ChatGPT Plus/Pro subscription ($0 API cost). Never baked into snapshots."
                    >
                      <Textarea
                        id="codex-auth-json"
                        mono
                        rows={6}
                        value={codexAuthJsonInput}
                        onChange={(e) => {
                          setCodexAuthJsonInput(e.target.value);
                          if (error) setError(null);
                        }}
                        placeholder={'{\n  "tokens": {\n    "access_token": "..."\n  }\n}'}
                        spellCheck={false}
                      />
                    </Field>

                    <div className="flex items-center justify-between gap-2 pt-2">
                      {providerSecrets.codexAuthJson ? (
                        <Button
                          variant="danger"
                          size="sm"
                          loading={busyAction === 'remove'}
                          disabled={busyAction !== null}
                          icon={<Trash2 className="h-3.5 w-3.5" />}
                          onClick={() =>
                            void removeSecrets(
                              [providerSecrets.codexAuthJson],
                              'Codex subscription auth.json removed.',
                            )
                          }
                        >
                          Remove
                        </Button>
                      ) : (
                        <span />
                      )}
                      <Button
                        type="submit"
                        variant="primary"
                        size="sm"
                        loading={busyAction === 'save'}
                        disabled={busyAction !== null || !codexAuthJsonInput.trim()}
                      >
                        {providerSecrets.codexAuthJson ? 'Update auth.json' : 'Save auth.json'}
                      </Button>
                    </div>
                  </form>
                ) : (
                  renderSingleTokenForm({
                    inputId: 'openai-api-key',
                    secretKey: 'OPENAI_API_KEY',
                    existing: providerSecrets.openaiApiKey,
                    savedLabel: 'OpenAI API key saved',
                    fieldLabel: 'OpenAI API key',
                    placeholder: 'sk-proj-...',
                    hint: 'Used for Codex when no subscription auth.json is configured.',
                    saveSuccessText: 'OpenAI API key saved.',
                    removeSuccessText: 'OpenAI API key removed.',
                    noun: 'key',
                  })
                )}
              </div>
            )}

            {activeId === 'antigravity' && (
              <div className="space-y-4">
                <Tabs
                  variant="segmented"
                  size="sm"
                  ariaLabel="Google Antigravity headless authentication"
                  value={antigravityMode}
                  onChange={(next) => {
                    setAntigravityMode(next);
                    clearTransientInputs();
                  }}
                  items={[
                    { id: 'gemini_api_key', label: 'Gemini API Key' },
                    { id: 'cloud_adc', label: 'Google Cloud ADC' },
                  ]}
                />

                {antigravityMode === 'gemini_api_key' ? (
                  renderSingleTokenForm({
                    inputId: 'gemini-api-key',
                    secretKey: 'GEMINI_API_KEY',
                    existing: providerSecrets.geminiApiKey,
                    savedLabel: 'Gemini API key saved',
                    fieldLabel: 'Gemini API key',
                    placeholder: 'AIza...',
                    hint: 'Injected at runtime into /run/litchi/env.sh.',
                    saveSuccessText: 'Gemini API key saved.',
                    removeSuccessText: 'Gemini API key removed.',
                    noun: 'key',
                  })
                ) : (
                  <form onSubmit={(e) => void handleSaveAdc(e)} className="space-y-4">
                    {renderSavedBanner(
                      providerSecrets.googleAdcJson,
                      'Google Cloud ADC JSON saved',
                    )}

                    <Field
                      label="Application Default Credentials (JSON)"
                      htmlFor="google-adc-json"
                      hint="Materialized to /run/litchi/gcp-adc.json (tmpfs) on environment boot."
                    >
                      <Textarea
                        id="google-adc-json"
                        mono
                        rows={6}
                        value={adcJsonInput}
                        onChange={(e) => {
                          setAdcJsonInput(e.target.value);
                          if (error) setError(null);
                        }}
                        placeholder={'{\n  "type": "authorized_user",\n  "client_id": "..."\n}'}
                        spellCheck={false}
                      />
                    </Field>

                    <Disclosure
                      title="Project & location overrides"
                      summary={
                        providerSecrets.googleQuotaProject || providerSecrets.googleCloudLocation
                          ? 'Configured'
                          : 'Optional'
                      }
                      defaultOpen={Boolean(
                        providerSecrets.googleQuotaProject || providerSecrets.googleCloudLocation,
                      )}
                      variant="subtle"
                    >
                      <div className="space-y-3">
                        <Field
                          label="Quota project"
                          htmlFor="google-quota-project"
                          labelRight={
                            providerSecrets.googleQuotaProject ? (
                              <Badge size="sm" tone="success">
                                Saved
                              </Badge>
                            ) : undefined
                          }
                        >
                          <Input
                            id="google-quota-project"
                            mono
                            value={adcQuotaProjectInput}
                            onChange={(e) => setAdcQuotaProjectInput(e.target.value)}
                            placeholder="my-gcp-project"
                            spellCheck={false}
                          />
                        </Field>

                        <Field
                          label="Cloud location"
                          htmlFor="google-cloud-location"
                          labelRight={
                            providerSecrets.googleCloudLocation ? (
                              <Badge size="sm" tone="success">
                                Saved
                              </Badge>
                            ) : undefined
                          }
                        >
                          <Input
                            id="google-cloud-location"
                            mono
                            value={adcLocationInput}
                            onChange={(e) => setAdcLocationInput(e.target.value)}
                            placeholder="us-central1"
                            spellCheck={false}
                          />
                        </Field>
                      </div>
                    </Disclosure>

                    <div className="flex items-center justify-between gap-2 pt-2">
                      {hasAdcConfig ? (
                        <Button
                          variant="danger"
                          size="sm"
                          loading={busyAction === 'remove'}
                          disabled={busyAction !== null}
                          icon={<Trash2 className="h-3.5 w-3.5" />}
                          onClick={() =>
                            void removeSecrets(
                              [
                                providerSecrets.googleAdcJson,
                                providerSecrets.googleQuotaProject,
                                providerSecrets.googleCloudLocation,
                              ],
                              'Google Cloud ADC credentials removed.',
                            )
                          }
                        >
                          Remove
                        </Button>
                      ) : (
                        <span />
                      )}
                      <Button
                        type="submit"
                        variant="primary"
                        size="sm"
                        loading={busyAction === 'save'}
                        disabled={!canSaveAdc}
                      >
                        {providerSecrets.googleAdcJson ? 'Update credentials' : 'Save credentials'}
                      </Button>
                    </div>
                  </form>
                )}
              </div>
            )}
          </div>
        )}
      </Drawer>
    </div>
  );
}
