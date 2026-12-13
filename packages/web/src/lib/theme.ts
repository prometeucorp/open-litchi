import { useCallback, useEffect, useState } from 'react';

export type ThemeMode = 'dark' | 'light';

export const THEME_STORAGE_KEY = 'litchi_theme';

const listeners = new Set<(mode: ThemeMode) => void>();

function normalizeTheme(raw: unknown): ThemeMode {
  return raw === 'light' ? 'light' : 'dark';
}

function applyThemeToDocument(mode: ThemeMode): void {
  if (typeof document === 'undefined') return;
  const root = document.documentElement;
  root.dataset.theme = mode;
  root.classList.toggle('dark', mode === 'dark');
}

export function getTheme(): ThemeMode {
  if (typeof document !== 'undefined') {
    const attr = document.documentElement.dataset.theme;
    if (attr === 'light' || attr === 'dark') {
      return attr;
    }
  }
  if (typeof window !== 'undefined') {
    try {
      const saved = window.localStorage.getItem(THEME_STORAGE_KEY);
      if (saved === 'light' || saved === 'dark') {
        return saved;
      }
    } catch {
      // Ignore storage access errors in restricted contexts
    }
  }
  return 'dark';
}

export function setTheme(mode: ThemeMode): void {
  const next = normalizeTheme(mode);
  applyThemeToDocument(next);
  if (typeof window !== 'undefined') {
    try {
      window.localStorage.setItem(THEME_STORAGE_KEY, next);
    } catch {
      // Ignore storage access errors in restricted contexts
    }
  }
  for (const listener of listeners) {
    listener(next);
  }
}

export function toggleTheme(): ThemeMode {
  const next: ThemeMode = getTheme() === 'dark' ? 'light' : 'dark';
  setTheme(next);
  return next;
}

export function useTheme(): {
  theme: ThemeMode;
  setTheme: (mode: ThemeMode) => void;
  toggleTheme: () => void;
} {
  const [theme, setThemeState] = useState<ThemeMode>(() => getTheme());

  useEffect(() => {
    const current = getTheme();
    applyThemeToDocument(current);
    setThemeState(current);

    const onChange = (next: ThemeMode) => setThemeState(next);
    listeners.add(onChange);

    const onStorage = (e: StorageEvent) => {
      if (e.key === THEME_STORAGE_KEY) {
        const synced = normalizeTheme(e.newValue);
        applyThemeToDocument(synced);
        setThemeState(synced);
      }
    };
    window.addEventListener('storage', onStorage);

    return () => {
      listeners.delete(onChange);
      window.removeEventListener('storage', onStorage);
    };
  }, []);

  const handleSetTheme = useCallback((mode: ThemeMode) => {
    setTheme(mode);
  }, []);

  const handleToggle = useCallback(() => {
    toggleTheme();
  }, []);

  return {
    theme,
    setTheme: handleSetTheme,
    toggleTheme: handleToggle,
  };
}
