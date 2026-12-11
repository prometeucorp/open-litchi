import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  AlertCircle,
  Check,
  Copy,
  Eye,
  EyeOff,
  KeyRound,
  Link2,
  ShieldCheck,
  Smartphone,
  Terminal,
  X,
} from 'lucide-react';
import {
  buildAutoLoginUrl,
  extractTokenInput,
  getAuthToken,
  setAuthToken,
} from '../lib/api';

interface AuthModalProps {
  open: boolean;
  required?: boolean;
  onClose: () => void;
  onSaved: () => void;
}

const LOGIN_URL_CMD = 'litchi-server --login-url';

async function copyTextToClipboard(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // Fallback below for non-HTTPS LAN / Tailscale HTTP origins
  }
  try {
    const el = document.createElement('textarea');
    el.value = text;
    el.setAttribute('readonly', '');
    el.style.position = 'fixed';
    el.style.opacity = '0';
    document.body.appendChild(el);
    el.select();
    const ok = document.execCommand('copy');
    document.body.removeChild(el);
    return ok;
  } catch {
    return false;
  }
}

export function AuthModal({ open, required = false, onClose, onSaved }: AuthModalProps) {
  const [savedToken, setSavedToken] = useState(() => getAuthToken());
  const [inputValue, setInputValue] = useState(() => getAuthToken());
  const [showToken, setShowToken] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [copiedCmd, setCopiedCmd] = useState(false);
  const [copiedLink, setCopiedLink] = useState(false);

  const cmdTimerRef = useRef<number | null>(null);
  const linkTimerRef = useRef<number | null>(null);

  // Sync persisted token each time the modal opens
  useEffect(() => {
    if (!open) return;
    const current = getAuthToken();
    setSavedToken(current);
    setInputValue(current);
    setShowToken(false);
    setError(null);
    setCopiedCmd(false);
    setCopiedLink(false);
  }, [open]);

  // Allow Escape to close when authentication is not blocking
  useEffect(() => {
    if (!open || required) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        onClose();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [open, required, onClose]);

  useEffect(() => {
    return () => {
      if (cmdTimerRef.current !== null) window.clearTimeout(cmdTimerRef.current);
      if (linkTimerRef.current !== null) window.clearTimeout(linkTimerRef.current);
    };
  }, []);

  const extractedPreview = useMemo(() => extractTokenInput(inputValue), [inputValue]);
  const wasNormalized = Boolean(inputValue.trim()) && extractedPreview !== inputValue.trim();

  if (!open) return null;

  const isAuthenticated = !required && Boolean(savedToken);
  const currentOrigin =
    typeof window !== 'undefined' && window.location ? window.location.origin : '';
  const isLocalhostOrigin =
    typeof window !== 'undefined' &&
    (window.location.hostname === '127.0.0.1' || window.location.hostname === 'localhost');

  const handleCopyCommand = async () => {
    const ok = await copyTextToClipboard(LOGIN_URL_CMD);
    if (!ok) return;
    setCopiedCmd(true);
    if (cmdTimerRef.current !== null) window.clearTimeout(cmdTimerRef.current);
    cmdTimerRef.current = window.setTimeout(() => {
      setCopiedCmd(false);
      cmdTimerRef.current = null;
    }, 2000);
  };

  const handleCopyQuickLoginLink = async () => {
    if (!savedToken) return;
    const url = buildAutoLoginUrl(savedToken);
    const ok = await copyTextToClipboard(url);
    if (!ok) return;
    setCopiedLink(true);
    if (linkTimerRef.current !== null) window.clearTimeout(linkTimerRef.current);
    linkTimerRef.current = window.setTimeout(() => {
      setCopiedLink(false);
      linkTimerRef.current = null;
    }, 2200);
  };

  const handleSubmit = (e: FormEvent) => {
    e.preventDefault();
    const cleaned = extractTokenInput(inputValue);
    if (required && !cleaned) {
      setError('Cole o token ou o link completo (#token=...) para continuar.');
      return;
    }
    setError(null);
    setAuthToken(cleaned);
    setSavedToken(cleaned);
    setInputValue(cleaned);
    onSaved();
  };

  const handleClear = () => {
    setInputValue('');
    setSavedToken('');
    setError(null);
    setAuthToken('');
    onSaved();
  };

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4 backdrop-blur-sm"
      role="dialog"
      aria-modal="true"
      aria-labelledby="auth-modal-title"
    >
      <div className="w-full max-w-lg rounded-xl border border-zinc-800 bg-zinc-950 shadow-2xl">
        {/* Header */}
        <div className="flex items-start justify-between gap-3 border-b border-zinc-800 px-5 py-4">
          <div className="flex items-start gap-3">
            <div className="mt-0.5 flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-emerald-500/30 bg-emerald-500/10 text-emerald-400">
              <KeyRound className="h-4 w-4" />
            </div>
            <div>
              <h2 id="auth-modal-title" className="text-sm font-semibold text-zinc-100">
                Acesso à Control Tower
              </h2>
              <p className="mt-0.5 text-xs leading-relaxed text-zinc-400">
                Sua Control Tower está acessível na rede (Tailscale/LAN) e protegida por chave de acesso.
              </p>
            </div>
          </div>
          {!required && (
            <button
              type="button"
              onClick={onClose}
              className="rounded-md p-1 text-zinc-400 transition hover:bg-zinc-900 hover:text-zinc-200"
              aria-label="Fechar"
            >
              <X className="h-4 w-4" />
            </button>
          )}
        </div>

        <div className="space-y-4 p-5">
          {/* Invalid/expired saved token notice */}
          {required && savedToken && (
            <div className="flex items-start gap-2 rounded-lg border border-amber-500/35 bg-amber-500/10 px-3 py-2.5 text-xs text-amber-200">
              <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-400" />
              <span>
                A chave salva neste navegador não foi aceita pelo servidor. Gere um novo link abaixo ou cole o token atualizado.
              </span>
            </div>
          )}

          {/* Already authenticated: quick-share auto-login link card */}
          {isAuthenticated && (
            <div className="rounded-lg border border-emerald-500/30 bg-emerald-500/[0.06] p-3.5">
              <div className="flex items-start gap-2.5">
                <div className="mt-0.5 flex h-7 w-7 shrink-0 items-center justify-center rounded-md border border-emerald-500/30 bg-emerald-500/15 text-emerald-400">
                  <Smartphone className="h-3.5 w-3.5" />
                </div>
                <div className="min-w-0 flex-1">
                  <h3 className="text-xs font-semibold text-zinc-100">
                    Acesso em outro navegador ou celular
                  </h3>
                  <p className="mt-0.5 text-[11px] leading-relaxed text-zinc-400">
                    Copie o link abaixo para abrir a Control Tower já conectada em outro dispositivo em 1 clique, sem tocar em arquivos <code className="text-zinc-300">.env</code>.
                  </p>
                  <div className="mt-2.5 flex flex-wrap items-center gap-2">
                    <button
                      type="button"
                      onClick={() => void handleCopyQuickLoginLink()}
                      className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400"
                    >
                      {copiedLink ? (
                        <>
                          <Check className="h-3.5 w-3.5 stroke-[2.5]" />
                          Link copiado!
                        </>
                      ) : (
                        <>
                          <Link2 className="h-3.5 w-3.5" />
                          Copiar link de acesso rápido
                        </>
                      )}
                    </button>
                    {currentOrigin && (
                      <span className="truncate font-mono text-[10.5px] text-zinc-500">
                        {currentOrigin}/#token=••••••••
                      </span>
                    )}
                  </div>
                  {isLocalhostOrigin && (
                    <p className="mt-2 text-[10.5px] text-zinc-500">
                      Dica: para abrir no celular, acesse pelo IP Tailscale/LAN ou use o comando abaixo.
                    </p>
                  )}
                </div>
              </div>
            </div>
          )}

          {/* Friendly CLI command block */}
          <div className="rounded-lg border border-zinc-800/90 bg-zinc-900/60 p-3">
            <div className="flex items-center gap-1.5 text-[11px] text-zinc-400">
              <Terminal className="h-3.5 w-3.5 shrink-0 text-emerald-400" />
              <span>
                No terminal onde o Open Litchi está rodando, execute para gerar um link de acesso automático:
              </span>
            </div>
            <div className="mt-2 flex items-center justify-between gap-2 rounded-md border border-zinc-800 bg-zinc-950 px-3 py-2">
              <code className="truncate font-mono text-xs text-emerald-300 select-all">
                {LOGIN_URL_CMD}
              </code>
              <button
                type="button"
                onClick={() => void handleCopyCommand()}
                className="inline-flex shrink-0 items-center gap-1 rounded-md border border-zinc-800 bg-zinc-900 px-2 py-1 text-[11px] font-medium text-zinc-300 transition hover:border-emerald-500/40 hover:text-emerald-300"
              >
                {copiedCmd ? (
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

          {/* Token / URL input form */}
          <form onSubmit={handleSubmit} className="space-y-3.5">
            <div>
              <label htmlFor="auth-token-input" className="mb-1.5 block text-xs font-medium text-zinc-300">
                Chave de acesso ou link
              </label>
              <div className="relative">
                <input
                  id="auth-token-input"
                  type={showToken ? 'text' : 'password'}
                  value={inputValue}
                  onChange={(e) => {
                    setInputValue(e.target.value);
                    if (error) setError(null);
                  }}
                  placeholder="Cole o token ou o link completo (#token=...)"
                  autoFocus={required || !savedToken}
                  autoComplete="off"
                  spellCheck={false}
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-900/90 py-2 pr-9 pl-3 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                />
                <button
                  type="button"
                  onClick={() => setShowToken((v) => !v)}
                  className="absolute inset-y-0 right-1.5 my-auto flex h-7 w-7 items-center justify-center rounded-md text-zinc-500 transition hover:bg-zinc-800 hover:text-zinc-300"
                  aria-label={showToken ? 'Ocultar chave' : 'Mostrar chave'}
                  title={showToken ? 'Ocultar chave' : 'Mostrar chave'}
                >
                  {showToken ? <EyeOff className="h-3.5 w-3.5" /> : <Eye className="h-3.5 w-3.5" />}
                </button>
              </div>

              {error ? (
                <p className="mt-1.5 text-[11px] text-rose-400">{error}</p>
              ) : wasNormalized && extractedPreview ? (
                <p className="mt-1.5 text-[11px] text-emerald-400">
                  Link ou variável detectado — a chave será extraída automaticamente ao salvar.
                </p>
              ) : (
                <p className="mt-1.5 text-[11px] text-zinc-500">
                  Aceita o link completo (<code className="text-zinc-400">#token=...</code>),{' '}
                  <code className="text-zinc-400">LITCHI_AUTH_TOKEN=...</code> ou apenas o token. Salvo no navegador e sincronizado no cookie{' '}
                  <code className="text-zinc-400">litchi_token</code>.
                </p>
              )}
            </div>

            <div className="flex items-center justify-between pt-1">
              {savedToken || inputValue ? (
                <button
                  type="button"
                  onClick={handleClear}
                  className="text-xs text-zinc-400 transition hover:text-rose-400"
                >
                  Limpar chave
                </button>
              ) : (
                <span />
              )}
              <div className="flex items-center gap-2">
                {!required && (
                  <button
                    type="button"
                    onClick={onClose}
                    className="rounded-lg border border-zinc-800 px-3 py-1.5 text-xs font-medium text-zinc-300 transition hover:bg-zinc-900"
                  >
                    Fechar
                  </button>
                )}
                <button
                  type="submit"
                  className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400"
                >
                  <ShieldCheck className="h-3.5 w-3.5" />
                  {required ? 'Entrar na Torre' : 'Salvar chave'}
                </button>
              </div>
            </div>
          </form>
        </div>
      </div>
    </div>
  );
}
