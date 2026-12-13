import { useEffect, useMemo, useState, type FormEvent } from 'react';
import { AlertCircle, Eye, EyeOff, Globe, Smartphone, Terminal } from 'lucide-react';
import {
  buildAutoLoginUrl,
  extractTokenInput,
  getAuthToken,
  sanitizePreviewReturnTo,
  setAuthToken,
} from '../api/client';
import { Button, CopyButton, Dialog, Field, Input } from './ui';

export interface AuthModalProps {
  open: boolean;
  required?: boolean;
  returnTo?: string | null;
  onClose: () => void;
  onSaved: () => void;
}

const LOGIN_URL_CMD = 'litchi-server --login-url';

export function AuthModal({
  open,
  required = false,
  returnTo,
  onClose,
  onSaved,
}: AuthModalProps) {
  const [savedToken, setSavedToken] = useState(() => getAuthToken());
  const [inputValue, setInputValue] = useState(() => getAuthToken());
  const [showToken, setShowToken] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const safeReturnTo = useMemo(() => sanitizePreviewReturnTo(returnTo), [returnTo]);

  useEffect(() => {
    if (!open) return;
    const current = getAuthToken();
    setSavedToken(current);
    setInputValue(required ? '' : current);
    setShowToken(false);
    setError(null);
  }, [open, required]);

  const extractedPreview = useMemo(() => extractTokenInput(inputValue), [inputValue]);
  const wasNormalized = Boolean(inputValue.trim()) && extractedPreview !== inputValue.trim();

  const isAuthenticated = !required && Boolean(savedToken);
  const signInUrl = useMemo(
    () => (savedToken ? buildAutoLoginUrl(savedToken) : ''),
    [savedToken],
  );

  const handleSubmit = (e: FormEvent) => {
    e.preventDefault();
    const cleaned = extractTokenInput(inputValue);
    if (required && !cleaned) {
      setError('Paste an access token or sign-in link to continue.');
      return;
    }
    setError(null);
    setAuthToken(cleaned);
    setSavedToken(cleaned);
    setInputValue(cleaned);
    if (cleaned && safeReturnTo) {
      window.location.assign(safeReturnTo);
      return;
    }
    onSaved();
  };

  const handleClear = () => {
    setAuthToken('');
    setSavedToken('');
    setInputValue('');
    setError(null);
    onSaved();
  };

  return (
    <Dialog
      open={open}
      onClose={required ? () => undefined : onClose}
      size="sm"
      closeOnBackdrop={!required}
      hideCloseButton={required}
      title={required ? 'Sign in to Open Litchi' : 'Access & Sign-in'}
      description={
        safeReturnTo
          ? 'Sign in to authorize access to the requested Review App preview.'
          : required
            ? 'This server requires an access token.'
            : 'Open Open Litchi on another device or update your saved access token.'
      }
      footer={
        <div className="flex w-full items-center justify-between gap-2">
          {savedToken || inputValue ? (
            <Button variant="ghost" size="sm" onClick={handleClear}>
              Clear token
            </Button>
          ) : (
            <span />
          )}

          <div className="flex items-center gap-2">
            {!required && (
              <Button variant="secondary" size="sm" onClick={onClose}>
                Cancel
              </Button>
            )}
            <Button type="submit" form="auth-modal-form" variant="primary" size="sm">
              {safeReturnTo ? 'Sign in & open preview' : required ? 'Sign in' : 'Save token'}
            </Button>
          </div>
        </div>
      }
    >
      <div className="space-y-4">
        {safeReturnTo && (
          <div className="flex items-start gap-2 rounded-lg border border-status-info/30 bg-status-info-soft px-3 py-2.5 text-[12px] text-status-info">
            <Globe className="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <span>
              After signing in, you will be redirected back to your Review App preview automatically.
            </span>
          </div>
        )}

        {required && savedToken && (
          <div className="flex items-start gap-2 rounded-lg border border-status-attention/35 bg-status-attention-soft px-3 py-2.5 text-[12px] text-status-attention">
            <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <span>
              The saved token was rejected by the server. Paste a valid token or generate a new sign-in link.
            </span>
          </div>
        )}

        {isAuthenticated && signInUrl && (
          <div className="flex items-center justify-between gap-3 rounded-lg border border-line bg-rail/60 p-3">
            <div className="flex min-w-0 items-center gap-2.5">
              <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-md border border-line bg-surface text-ink-secondary">
                <Smartphone className="h-3.5 w-3.5" />
              </div>
              <div className="min-w-0">
                <div className="text-[12.5px] font-medium text-ink">Open on another device</div>
                <div className="text-[11.5px] text-ink-secondary">
                  One-click sign-in link for another browser.
                </div>
              </div>
            </div>
            <CopyButton
              value={signInUrl}
              label="Copy sign-in link"
              copiedLabel="Copied"
              variant="secondary"
              size="xs"
            />
          </div>
        )}

        <div className="space-y-1.5">
          <div className="flex items-center gap-1.5 text-[12px] text-ink-secondary">
            <Terminal className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
            <span>Run on the server to print a sign-in link:</span>
          </div>
          <div className="flex items-center justify-between gap-2 rounded-lg border border-line bg-rail px-3 py-2">
            <code className="truncate font-mono text-[12px] text-ink select-all">
              {LOGIN_URL_CMD}
            </code>
            <CopyButton value={LOGIN_URL_CMD} size="xs" variant="ghost" />
          </div>
        </div>

        <form id="auth-modal-form" onSubmit={handleSubmit}>
          <Field
            label="Access token or sign-in link"
            htmlFor="auth-token-input"
            error={error ?? undefined}
            hint={
              !error && wasNormalized && extractedPreview
                ? 'Token detected and will be extracted automatically.'
                : undefined
            }
          >
            <div className="relative">
              <Input
                id="auth-token-input"
                type={showToken ? 'text' : 'password'}
                mono
                invalid={Boolean(error)}
                value={inputValue}
                onChange={(e) => {
                  setInputValue(e.target.value);
                  if (error) setError(null);
                }}
                placeholder="Paste access token or sign-in link"
                autoFocus={required || !savedToken}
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
        </form>
      </div>
    </Dialog>
  );
}
