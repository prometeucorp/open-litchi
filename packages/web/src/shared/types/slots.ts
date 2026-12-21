import type { ReactNode } from 'react';
import type { StatusTone } from '../components/ui';

export interface ActiveRunBadgeSummary {
  runId: string;
  label: string;
  tone: StatusTone;
  needsAttention?: boolean;
  isActive?: boolean;
}

/**
 * Layer-agnostic IoC bridge injected into Hub Environment views ONLY when
 * Layer 2 (Autonomous Control Tower) is enabled and loaded by the app shell.
 */
export interface EnvironmentRunBridge {
  onLaunchRun: (envId: string) => void;
  onInspectRun: (runId: string) => void;
  activeRunByEnvId?: Record<string, ActiveRunBadgeSummary>;
}

/**
 * Layer-agnostic render slot for injecting optional L2 blueprint fields
 * (e.g. `agent:` YAML section) inside ProjectsView without any Hub -> L2 import.
 */
export type ProjectBlueprintExtension = (props: {
  yaml: string;
  onChangeYaml: (nextYaml: string) => void;
}) => ReactNode;

/**
 * Layer-agnostic Settings tab descriptor injected into HubSettingsView by the
 * app shell when optional modules (such as Autonomous Control Tower) are active.
 */
export interface SettingsExtensionTab {
  id: string;
  label: string;
  icon: ReactNode;
  count?: number;
  onRefresh?: () => void | Promise<void>;
  render: () => ReactNode;
}
