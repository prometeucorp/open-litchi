import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from 'react';
import { APIError, sharedApi } from '../shared/api/client';
import {
  getPreviewWildcardDomain,
  getSupportedDrivers,
  isAutonomousEnabled,
  isBrainEnabled,
  isSshTunnelEnabled,
  type ServerInfo,
} from '../shared/types/server';

export interface CapabilityContextValue {
  serverInfo: ServerInfo | null;
  loaded: boolean;
  autonomousEnabled: boolean;
  brainEnabled: boolean;
  sshTunnelEnabled: boolean;
  llmProxyEnabled: boolean;
  previewWildcardDomain: string;
  supportedDrivers: string[];
  refreshServerInfo: () => Promise<ServerInfo | null>;
  setServerInfo: (info: ServerInfo) => void;
}

const CapabilityContext = createContext<CapabilityContextValue | null>(null);

export interface CapabilityProviderProps {
  authRevision: number;
  onAuthRequired: () => void;
  children: ReactNode;
}

export function CapabilityProvider({
  authRevision,
  onAuthRequired,
  children,
}: CapabilityProviderProps) {
  const [serverInfo, setServerInfoState] = useState<ServerInfo | null>(null);
  const [loaded, setLoaded] = useState(false);

  const refreshServerInfo = useCallback(async (): Promise<ServerInfo | null> => {
    try {
      const info = await sharedApi.getServerInfo();
      setServerInfoState(info);
      setLoaded(true);
      return info;
    } catch (err) {
      if (err instanceof APIError && err.status === 401) {
        onAuthRequired();
      }
      setLoaded(true);
      return null;
    }
  }, [onAuthRequired]);

  useEffect(() => {
    void refreshServerInfo();
  }, [refreshServerInfo, authRevision]);

  const setServerInfo = useCallback((info: ServerInfo) => {
    setServerInfoState(info);
    setLoaded(true);
  }, []);

  const value = useMemo<CapabilityContextValue>(
    () => ({
      serverInfo,
      loaded,
      // Fail-closed: false until serverInfo explicitly reports autonomous_enabled / brain_enabled === true
      autonomousEnabled: isAutonomousEnabled(serverInfo),
      brainEnabled: isBrainEnabled(serverInfo),
      sshTunnelEnabled: isSshTunnelEnabled(serverInfo),
      llmProxyEnabled: Boolean(serverInfo?.capabilities?.llm_proxy_enabled),
      previewWildcardDomain: getPreviewWildcardDomain(serverInfo),
      supportedDrivers: getSupportedDrivers(serverInfo),
      refreshServerInfo,
      setServerInfo,
    }),
    [serverInfo, loaded, refreshServerInfo, setServerInfo],
  );

  return <CapabilityContext.Provider value={value}>{children}</CapabilityContext.Provider>;
}

export function useCapabilities(): CapabilityContextValue {
  const ctx = useContext(CapabilityContext);
  if (!ctx) {
    throw new Error('useCapabilities must be used inside CapabilityProvider');
  }
  return ctx;
}
