export const PROVIDER_SECRET_KEYS = [
  'CLAUDE_CODE_OAUTH_TOKEN',
  'ANTHROPIC_API_KEY',
  'CODEX_AUTH_JSON',
  'OPENAI_API_KEY',
  'GEMINI_API_KEY',
  'GOOGLE_APPLICATION_CREDENTIALS_JSON',
  'GOOGLE_CLOUD_QUOTA_PROJECT',
  'GOOGLE_CLOUD_LOCATION',
  'GITHUB_TOKEN',
  'TYPESAFE_API_KEY',
] as const;

export type ProviderSecretKey = (typeof PROVIDER_SECRET_KEYS)[number];

export const PROVIDER_SECRET_KEY_SET = new Set<string>(PROVIDER_SECRET_KEYS);

export const PROVIDER_KEY_OWNER: Record<string, string> = {
  CLAUDE_CODE_OAUTH_TOKEN: 'Claude Code',
  ANTHROPIC_API_KEY: 'Claude Code',
  CODEX_AUTH_JSON: 'OpenAI Codex',
  OPENAI_API_KEY: 'OpenAI Codex',
  GEMINI_API_KEY: 'Google Antigravity',
  GOOGLE_APPLICATION_CREDENTIALS_JSON: 'Google Antigravity',
  GOOGLE_CLOUD_QUOTA_PROJECT: 'Google Antigravity',
  GOOGLE_CLOUD_LOCATION: 'Google Antigravity',
  GITHUB_TOKEN: 'GitHub',
  TYPESAFE_API_KEY: 'TypeSafe Jev',
};

// JSON blob secrets (CODEX_AUTH_JSON, GOOGLE_APPLICATION_CREDENTIALS_JSON) are excluded so JSON structure stays intact.
export const SINGLE_TOKEN_PROVIDER_KEYS = new Set<string>([
  'CLAUDE_CODE_OAUTH_TOKEN',
  'ANTHROPIC_API_KEY',
  'OPENAI_API_KEY',
  'GEMINI_API_KEY',
  'GITHUB_TOKEN',
  'GIT_TOKEN',
  'TYPESAFE_API_KEY',
]);

function escapeRegExp(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

/**
 * Normalizes single-token credentials copied from terminals:
 * strips optional leading `export KEY=` / `KEY=`, matching surrounding quotes,
 * and whitespace or line-wraps.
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

export function validateJsonObjectSecret(
  raw: string,
  emptyMsg = 'Paste a valid JSON object before saving.',
): { ok: true; value: string } | { ok: false; error: string } {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { ok: false, error: emptyMsg };
  }
  try {
    const parsed: unknown = JSON.parse(trimmed);
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
      return {
        ok: false,
        error: 'Credentials must be a valid JSON object.',
      };
    }
    return { ok: true, value: trimmed };
  } catch {
    return { ok: false, error: 'Invalid JSON syntax. Check the credentials file and try again.' };
  }
}
