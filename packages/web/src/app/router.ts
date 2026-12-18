import { useCallback, useEffect, useState } from 'react';

export type HubSection = 'environments' | 'projects' | 'fleet' | 'settings';
export type AutonomousSection = 'runs' | 'automations';
export type BrainSection = 'brain' | 'brain_circuits' | 'brain_studio';
export type NavSection = HubSection | AutonomousSection | BrainSection;

export type AppRoute =
  | { space: 'hub'; section: 'environments'; envId: string | null; tab?: string }
  | { space: 'hub'; section: 'projects'; projectId: string | null; tab?: string }
  | { space: 'hub'; section: 'fleet' }
  | { space: 'hub'; section: 'settings'; tab?: string }
  | { space: 'autonomous'; section: 'runs'; runId: string | null; tab?: string }
  | { space: 'autonomous'; section: 'automations' }
  | { space: 'brain'; section: 'brain'; threadId: string | null }
  | {
      space: 'brain';
      section: 'brain_circuits';
      flowId: string | null;
      threadId?: string | null;
      calibrationCaseId?: string | null;
    }
  | { space: 'brain'; section: 'brain_studio'; tab?: string };

function decodeSegment(seg: string): string {
  try {
    return decodeURIComponent(seg);
  } catch {
    return seg;
  }
}

export function parseRoute(pathname: string, search: string): AppRoute {
  const cleanPath = pathname.replace(/\/+$/, '') || '/';
  const segments = cleanPath.split('/').filter(Boolean).map(decodeSegment);
  const params = new URLSearchParams(search);
  const tab = params.get('tab') || undefined;

  if (segments.length === 0 || segments[0] === 'environments') {
    return {
      space: 'hub',
      section: 'environments',
      envId: segments[1] || null,
      tab,
    };
  }

  if (segments[0] === 'projects') {
    return {
      space: 'hub',
      section: 'projects',
      projectId: segments[1] || null,
      tab,
    };
  }

  if (segments[0] === 'fleet' || segments[0] === 'nodes') {
    return { space: 'hub', section: 'fleet' };
  }

  if (segments[0] === 'settings') {
    return { space: 'hub', section: 'settings', tab };
  }

  if (segments[0] === 'autonomous') {
    if (segments[1] === 'automations') {
      return { space: 'autonomous', section: 'automations' };
    }
    return {
      space: 'autonomous',
      section: 'runs',
      runId: segments[1] === 'runs' ? segments[2] || null : null,
      tab,
    };
  }

  if (segments[0] === 'brain') {
    if (segments[1] === 'circuits') {
      return {
        space: 'brain',
        section: 'brain_circuits',
        flowId: segments[2] || null,
        threadId: params.get('thread') || null,
        calibrationCaseId: params.get('case') || null,
      };
    }
    if (segments[1] === 'studio') {
      return {
        space: 'brain',
        section: 'brain_studio',
        tab,
      };
    }
    const threadId =
      segments[1] === 'threads'
        ? segments[2] || null
        : segments[1] && segments[1] !== 'inbox'
          ? segments[1]
          : null;
    return {
      space: 'brain',
      section: 'brain',
      threadId,
    };
  }

  // Fallback for unknown paths -> Hub Environments
  return {
    space: 'hub',
    section: 'environments',
    envId: null,
  };
}

export function buildRouteUrl(route: AppRoute): string {
  const qs = (tab?: string) => (tab ? `?tab=${encodeURIComponent(tab)}` : '');
  switch (route.section) {
    case 'environments':
      return route.envId
        ? `/environments/${encodeURIComponent(route.envId)}${qs(route.tab)}`
        : '/environments';
    case 'projects':
      return route.projectId
        ? `/projects/${encodeURIComponent(route.projectId)}${qs(route.tab)}`
        : '/projects';
    case 'fleet':
      return '/fleet';
    case 'settings':
      return `/settings${qs(route.tab)}`;
    case 'runs':
      return route.runId
        ? `/autonomous/runs/${encodeURIComponent(route.runId)}${qs(route.tab)}`
        : '/autonomous/runs';
    case 'automations':
      return '/autonomous/automations';
    case 'brain':
      return route.threadId
        ? `/brain/threads/${encodeURIComponent(route.threadId)}`
        : '/brain';
    case 'brain_circuits': {
      const base = route.flowId
        ? `/brain/circuits/${encodeURIComponent(route.flowId)}`
        : '/brain/circuits';
      const searchParams = new URLSearchParams();
      if (route.threadId) searchParams.set('thread', route.threadId);
      if (route.calibrationCaseId) searchParams.set('case', route.calibrationCaseId);
      const q = searchParams.toString();
      return q ? `${base}?${q}` : base;
    }
    case 'brain_studio':
      return `/brain/studio${qs(route.tab)}`;
  }
}

export function useAppRouter() {
  const [route, setRoute] = useState<AppRoute>(() =>
    typeof window !== 'undefined'
      ? parseRoute(window.location.pathname, window.location.search)
      : { space: 'hub', section: 'environments', envId: null },
  );

  useEffect(() => {
    // Normalize bare `/` to `/environments` without destroying query params like ?return_to=
    if (typeof window !== 'undefined' && window.location.pathname === '/') {
      const next = `/environments${window.location.search}${window.location.hash}`;
      window.history.replaceState(null, '', next);
    }

    const onPopState = () => {
      setRoute(parseRoute(window.location.pathname, window.location.search));
    };
    window.addEventListener('popstate', onPopState);
    return () => window.removeEventListener('popstate', onPopState);
  }, []);

  const navigate = useCallback((next: AppRoute, options?: { replace?: boolean }) => {
    const url = buildRouteUrl(next);
    if (typeof window !== 'undefined') {
      const current = `${window.location.pathname}${window.location.search}`;
      if (current !== url) {
        if (options?.replace) {
          window.history.replaceState(null, '', url);
        } else {
          window.history.pushState(null, '', url);
        }
      }
    }
    setRoute(next);
  }, []);

  return { route, navigate };
}
