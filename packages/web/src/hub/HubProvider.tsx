import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from 'react';
import { hubApi } from './api';
import type {
  CreateEnvironmentRequest,
  CreateProjectRequest,
  CreateSecretRequest,
  Environment,
  Node,
  Project,
  SecretMeta,
  UpdateEnvironmentRequest,
  UpdateProjectRequest,
} from './types';

export interface HubContextValue {
  nodes: Node[];
  projects: Project[];
  environments: Environment[];
  secrets: SecretMeta[];
  loading: boolean;
  refreshHub: (silent?: boolean) => Promise<void>;
  refreshSecrets: (silent?: boolean) => Promise<void>;
  upsertEnvironment: (env: Environment) => void;
  createEnvironment: (req: CreateEnvironmentRequest) => Promise<Environment>;
  updateEnvironment: (id: string, req: UpdateEnvironmentRequest) => Promise<Environment>;
  hibernateEnvironment: (id: string, force?: boolean) => Promise<Environment>;
  resumeEnvironment: (id: string) => Promise<Environment>;
  stopEnvironment: (id: string, force?: boolean) => Promise<Environment>;
  deleteEnvironment: (id: string, force?: boolean) => Promise<void>;
  createProject: (req: CreateProjectRequest) => Promise<Project>;
  updateProject: (id: string, req: UpdateProjectRequest) => Promise<Project>;
  deleteProject: (id: string, force?: boolean) => Promise<void>;
  createSecret: (req: CreateSecretRequest) => Promise<SecretMeta>;
  deleteSecret: (id: string) => Promise<void>;
}

const HubContext = createContext<HubContextValue | null>(null);

function replaceListIfChanged<T>(prev: T[], next: T[]): T[] {
  if (prev.length !== next.length) return next;
  return JSON.stringify(prev) === JSON.stringify(next) ? prev : next;
}

export interface HubProviderProps {
  authRequired: boolean;
  authRevision: number;
  onApiError: (err: unknown, silent?: boolean) => void;
  children: ReactNode;
}

export function HubProvider({
  authRequired,
  authRevision,
  onApiError,
  children,
}: HubProviderProps) {
  const [nodes, setNodes] = useState<Node[]>([]);
  const [projects, setProjects] = useState<Project[]>([]);
  const [environments, setEnvironments] = useState<Environment[]>([]);
  const [secrets, setSecrets] = useState<SecretMeta[]>([]);
  const [loading, setLoading] = useState(true);

  const upsertEnvironment = useCallback((updated: Environment) => {
    setEnvironments((prev) => {
      const idx = prev.findIndex((e) => e.id === updated.id);
      if (idx === -1) return [updated, ...prev];
      const next = [...prev];
      next[idx] = updated;
      return next;
    });
  }, []);

  const refreshHub = useCallback(
    async (silent = false) => {
      try {
        const [nodeList, projList, envList] = await Promise.all([
          hubApi.listNodes(),
          hubApi.listProjects(),
          hubApi.listEnvironments(),
        ]);
        const safeNodes = Array.isArray(nodeList) ? nodeList : [];
        const safeProjects = Array.isArray(projList) ? projList : [];
        const safeEnvs = Array.isArray(envList) ? envList : [];
        setNodes((prev) => replaceListIfChanged(prev, safeNodes));
        setProjects((prev) => replaceListIfChanged(prev, safeProjects));
        setEnvironments((prev) => replaceListIfChanged(prev, safeEnvs));
      } catch (err) {
        onApiError(err, silent);
      } finally {
        setLoading(false);
      }
    },
    [onApiError],
  );

  const refreshSecrets = useCallback(
    async (silent = true) => {
      try {
        const secList = await hubApi.listSecrets();
        const safeSecrets = Array.isArray(secList) ? secList : [];
        setSecrets((prev) => replaceListIfChanged(prev, safeSecrets));
      } catch (err) {
        onApiError(err, silent);
      }
    },
    [onApiError],
  );

  useEffect(() => {
    if (authRequired) return;
    void refreshHub(false);
    void refreshSecrets(true);
    const timer = window.setInterval(() => {
      if (typeof document !== 'undefined' && document.hidden) return;
      void refreshHub(true);
    }, 4000);
    const onVisibility = () => {
      if (typeof document !== 'undefined' && !document.hidden) {
        void refreshHub(true);
      }
    };
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, [authRequired, authRevision, refreshHub, refreshSecrets]);

  const createEnvironment = useCallback(
    async (req: CreateEnvironmentRequest): Promise<Environment> => {
      const created = await hubApi.createEnvironment(req);
      upsertEnvironment(created);
      return created;
    },
    [upsertEnvironment],
  );

  const updateEnvironment = useCallback(
    async (id: string, req: UpdateEnvironmentRequest): Promise<Environment> => {
      const updated = await hubApi.updateEnvironment(id, req);
      if (updated && updated.id) upsertEnvironment(updated);
      return updated;
    },
    [upsertEnvironment],
  );

  const hibernateEnvironment = useCallback(
    async (id: string, force = false): Promise<Environment> => {
      const updated = await hubApi.hibernateEnvironment(id, force);
      if (updated && updated.id) upsertEnvironment(updated);
      void refreshHub(true);
      return updated;
    },
    [upsertEnvironment, refreshHub],
  );

  const resumeEnvironment = useCallback(
    async (id: string): Promise<Environment> => {
      const updated = await hubApi.resumeEnvironment(id);
      if (updated && updated.id) upsertEnvironment(updated);
      void refreshHub(true);
      return updated;
    },
    [upsertEnvironment, refreshHub],
  );

  const stopEnvironment = useCallback(
    async (id: string, force = true): Promise<Environment> => {
      const updated = await hubApi.stopEnvironment(id, force);
      if (updated && updated.id) upsertEnvironment(updated);
      void refreshHub(true);
      return updated;
    },
    [upsertEnvironment, refreshHub],
  );

  const deleteEnvironment = useCallback(async (id: string, force = false): Promise<void> => {
    await hubApi.deleteEnvironment(id, force);
    setEnvironments((prev) => prev.filter((e) => e.id !== id));
  }, []);

  const createProject = useCallback(async (req: CreateProjectRequest): Promise<Project> => {
    const created = await hubApi.createProject(req);
    setProjects((prev) => [created, ...prev]);
    return created;
  }, []);

  const updateProject = useCallback(
    async (id: string, req: UpdateProjectRequest): Promise<Project> => {
      const updated = await hubApi.updateProject(id, req);
      setProjects((prev) => prev.map((p) => (p.id === id ? updated : p)));
      return updated;
    },
    [],
  );

  const deleteProject = useCallback(async (id: string, force = false): Promise<void> => {
    await hubApi.deleteProject(id, force);
    setProjects((prev) => prev.filter((p) => p.id !== id));
  }, []);

  const createSecret = useCallback(async (req: CreateSecretRequest): Promise<SecretMeta> => {
    const created = await hubApi.createSecret(req);
    setSecrets((prev) => [created, ...prev.filter((s) => s.id !== created.id)]);
    return created;
  }, []);

  const deleteSecret = useCallback(async (id: string): Promise<void> => {
    await hubApi.deleteSecret(id);
    setSecrets((prev) => prev.filter((s) => s.id !== id));
  }, []);

  const value = useMemo<HubContextValue>(
    () => ({
      nodes,
      projects,
      environments,
      secrets,
      loading,
      refreshHub,
      refreshSecrets,
      upsertEnvironment,
      createEnvironment,
      updateEnvironment,
      hibernateEnvironment,
      resumeEnvironment,
      stopEnvironment,
      deleteEnvironment,
      createProject,
      updateProject,
      deleteProject,
      createSecret,
      deleteSecret,
    }),
    [
      nodes,
      projects,
      environments,
      secrets,
      loading,
      refreshHub,
      refreshSecrets,
      upsertEnvironment,
      createEnvironment,
      updateEnvironment,
      hibernateEnvironment,
      resumeEnvironment,
      stopEnvironment,
      deleteEnvironment,
      createProject,
      updateProject,
      deleteProject,
      createSecret,
      deleteSecret,
    ],
  );

  return <HubContext.Provider value={value}>{children}</HubContext.Provider>;
}

export function useHub(): HubContextValue {
  const ctx = useContext(HubContext);
  if (!ctx) {
    throw new Error('useHub must be used inside HubProvider');
  }
  return ctx;
}
