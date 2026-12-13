import { useMemo, useState, type FormEvent } from 'react';
import { CheckCircle2, Eye, EyeOff, KeyRound, Terminal } from 'lucide-react';
import {
  buildAutoLoginUrl,
  extractTokenInput,
  getAuthToken,
  setAuthToken,
} from '../../shared/api/client';
import { Badge, Button, CopyButton, Field, Input } from '../../shared/components/ui';

const LOGIN_URL_CMD = 'litchi-server --login-url';

export interface AccessTabProps {
  onRefresh?: () => void | Promise<void>;
}

export function AccessTab({ onRefresh }: AccessTabProps) {
  const [savedToken, setSavedToken] = useState(() => getAuthToken());
  const [inputValue, setInputValue] = useState('');
  const [showToken, setShowToken] = useState(false);
  const [notice, setNotice] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  const extractedPreview = useMemo(() => extractTokenInput(inputValue), [inputValue]);
  const wasNormalized = Boolean(inputValue.trim()) && extractedPreview !== inputValue.trim();

  const isProtected = Boolean(savedToken);
  const signInUrl = useMemo(
    () => (savedToken ? buildAutoLoginUrl(savedToken) : ''),
    [savedToken],
  );
  const originLabel =
    typeof window !== 'undefined' && window.location ? window.location.origin : '';
  const cliLoginCmd = originLabel
    ? `litchi login --server ${originLabel}`
    : 'litchi login --server https://litchi.example.com';

  const handleSaveToken = (e: FormEvent) => {
    e.preventDefault();
    const cleaned = extractTokenInput(inputValue);
    if (!cleaned) {
      setError('Paste an access token or sign-in link before saving.');
      return;
    }
    setAuthToken(cleaned);
    setSavedToken(cleaned);
    setInputValue('');
    setShowToken(false);
    setError(null);
    setNotice('Access token saved in this browser.');
    void onRefresh?.();
  };

  const handleClearToken = () => {
    setAuthToken('');
    setSavedToken('');
    setInputValue('');
    setShowToken(false);
    setError(null);
    setNotice('Browser access token cleared.');
    void onRefresh?.();
  };

  return (
    <div className="space-y-4">
      <div>
        <h2 className="text-[14.5px] font-semibold tracking-tight text-ink">Access</h2>
        <p className="mt-0.5 text-[12.5px] text-ink-secondary">
          Manage your browser access token, CLI login, and cross-device sign-in link.
        </p>
      </div>

      <div className="divide-y divide-line-subtle overflow-hidden rounded-xl border border-line bg-surface">
        <div className="flex flex-wrap items-center justify-between gap-3 px-5 py-4">
          <div className="flex items-center gap-3">
            <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-line bg-rail text-ink-secondary">
              <KeyRound className="h-4 w-4" />
            </div>
            <div>
              <div className="text-[13.5px] font-medium text-ink">Operator access</div>
              <div className="text-[12px] text-ink-secondary">
                {isProtected
                  ? 'Authenticated with a browser access token.'
                  : 'No browser access token saved.'}
              </div>
            </div>
          </div>

          <Badge tone={isProtected ? 'success' : 'neutral'} dot>
            {isProtected ? 'Protected' : 'Local only'}
          </Badge>
        </div>

        {isProtected && signInUrl && (
          <div className="flex flex-wrap items-center justify-between gap-3 px-5 py-4">
            <div className="min-w-0">
              <div className="text-[13px] font-medium text-ink">Sign-in link</div>
              <p className="mt-0.5 text-[12px] text-ink-secondary">
                Open this link on another browser or device to sign in with one click.
              </p>
              {originLabel && (
                <div className="mt-1 truncate font-mono text-[11px] text-ink-muted">
                  {originLabel}/#token=••••••••
                </div>
              )}
            </div>

            <CopyButton
              value={signInUrl}
              label="Copy sign-in link"
              copiedLabel="Link copied"
              variant="secondary"
              size="sm"
            />
          </div>
        )}

        <form onSubmit={handleSaveToken} className="space-y-4 px-5 py-4">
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

          <Field
            label={isProtected ? 'Update browser token' : 'Add browser token'}
            htmlFor="access-token-input"
            hint={
              wasNormalized && extractedPreview
                ? 'Token detected and will be extracted automatically.'
                : 'Paste a raw token or a full sign-in link.'
            }
          >
            <div className="relative">
              <Input
                id="access-token-input"
                type={showToken ? 'text' : 'password'}
                mono
                value={inputValue}
                onChange={(e) => {
                  setInputValue(e.target.value);
                  if (error) setError(null);
                  if (notice) setNotice(null);
                }}
                placeholder="Paste access token or sign-in link"
                autoComplete="off"
                spellCheck={false}
                className="pr-9"
              />
              <button
                type="button"
                onClick={() => setShowToken((v) => !v)}
                className="absolute inset-y-0 right-1.5 my-auto flex h-7 w-7 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                aria-label={showToken ? 'Hide token' : 'Show token'}
              >
                {showToken ? <EyeOff className="h-3.5 w-3.5" /> : <Eye className="h-3.5 w-3.5" />}
              </button>
            </div>
          </Field>

          <div className="flex items-center justify-between gap-2">
            {isProtected ? (
              <Button variant="danger" size="sm" onClick={handleClearToken}>
                Clear token
              </Button>
            ) : (
              <span />
            )}
            <Button type="submit" variant="primary" size="sm" disabled={!inputValue.trim()}>
              {isProtected ? 'Update token' : 'Save token'}
            </Button>
          </div>
        </form>

        <div className="space-y-2 bg-rail/60 px-5 py-3.5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2 text-[12px] text-ink-secondary">
              <Terminal className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
              <span>Authenticate the local CLI &amp; Orca bridge:</span>
              <code className="rounded bg-elevated px-1.5 py-0.5 font-mono text-[11.5px] text-ink select-all">
                {cliLoginCmd}
              </code>
            </div>
            <CopyButton value={cliLoginCmd} size="xs" variant="ghost" />
          </div>

          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2 text-[12px] text-ink-secondary">
              <Terminal className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
              <span>Generate a sign-in link on the server:</span>
              <code className="rounded bg-elevated px-1.5 py-0.5 font-mono text-[11.5px] text-ink select-all">
                {LOGIN_URL_CMD}
              </code>
            </div>
            <CopyButton value={LOGIN_URL_CMD} size="xs" variant="ghost" />
          </div>
        </div>
      </div>
    </div>
  );
}
