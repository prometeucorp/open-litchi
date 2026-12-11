import { useState, type FormEvent } from 'react';
import { KeyRound, ShieldCheck, X } from 'lucide-react';
import { getAuthToken, setAuthToken } from '../lib/api';

interface AuthModalProps {
  open: boolean;
  required?: boolean;
  onClose: () => void;
  onSaved: () => void;
}

export function AuthModal({ open, required = false, onClose, onSaved }: AuthModalProps) {
  const [token, setToken] = useState(() => getAuthToken());

  if (!open) return null;

  const handleSubmit = (e: FormEvent) => {
    e.preventDefault();
    setAuthToken(token);
    onSaved();
  };

  const handleClear = () => {
    setToken('');
    setAuthToken('');
    onSaved();
  };

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4 backdrop-blur-sm"
      role="dialog"
      aria-modal="true"
    >
      <div className="w-full max-w-md rounded-xl border border-zinc-800 bg-zinc-950 shadow-2xl">
        <div className="flex items-center justify-between border-b border-zinc-800 px-5 py-4">
          <div className="flex items-center gap-2.5">
            <div className="flex h-8 w-8 items-center justify-center rounded-lg border border-emerald-500/30 bg-emerald-500/10 text-emerald-400">
              <KeyRound className="h-4 w-4" />
            </div>
            <div>
              <h2 className="text-sm font-semibold text-zinc-100">Autenticação da Torre</h2>
              <p className="text-xs text-zinc-400">
                {required
                  ? 'O servidor exige um token de acesso (LITCHI_AUTH_TOKEN).'
                  : 'Configure o token Bearer opcional do Control Plane.'}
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

        <form onSubmit={handleSubmit} className="space-y-4 p-5">
          <div>
            <label htmlFor="auth-token-input" className="mb-1.5 block text-xs font-medium text-zinc-300">
              Auth Token
            </label>
            <input
              id="auth-token-input"
              type="password"
              value={token}
              onChange={(e) => setToken(e.target.value)}
              placeholder="Cole o LITCHI_AUTH_TOKEN..."
              autoFocus
              className="w-full rounded-lg border border-zinc-800 bg-zinc-900/90 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
            />
            <p className="mt-1.5 text-[11px] text-zinc-500">
              Salvo localmente no navegador e sincronizado no cookie <code className="text-zinc-400">litchi_token</code> para WebSockets e Previews.
            </p>
          </div>

          <div className="flex items-center justify-between pt-1">
            {token ? (
              <button
                type="button"
                onClick={handleClear}
                className="text-xs text-zinc-400 transition hover:text-rose-400"
              >
                Limpar token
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
                  Cancelar
                </button>
              )}
              <button
                type="submit"
                className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400"
              >
                <ShieldCheck className="h-3.5 w-3.5" />
                Salvar Token
              </button>
            </div>
          </div>
        </form>
      </div>
    </div>
  );
}
