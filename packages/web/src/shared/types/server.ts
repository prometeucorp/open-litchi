export interface RecommendedURL {
  label: string;
  http_url: string;
  ws_url: string;
}

export interface ServerCapabilities {
  autonomous_enabled: boolean;
  brain_enabled?: boolean;
  ssh_tunnel_enabled: boolean;
  llm_proxy_enabled?: boolean;
  preview_wildcard_domain?: string;
  preview_scheme?: 'http' | 'https';
  supported_drivers: string[];
}

export interface ServerInfo {
  version: string;
  commit: string;
  build_date: string;
  listen_addr: string;
  is_loopback_only: boolean;
  public_url?: string;
  tailscale_dns?: string;
  tailscale_ip?: string;
  lan_ips?: string[];
  recommended_urls: RecommendedURL[];
  github_repo: string;
  ssh_available: boolean;
  ssh_hosts?: string[];
  ssh_keys?: string[];
  autonomous_enabled?: boolean;
  brain_enabled?: boolean;
  capabilities?: ServerCapabilities;
}

export function isAutonomousEnabled(info: ServerInfo | null | undefined): boolean {
  if (!info) return false;
  if (typeof info.capabilities?.autonomous_enabled === 'boolean') {
    return info.capabilities.autonomous_enabled;
  }
  return Boolean(info.autonomous_enabled);
}

export function isBrainEnabled(info: ServerInfo | null | undefined): boolean {
  if (!info) return false;
  if (typeof info.capabilities?.brain_enabled === 'boolean') {
    return info.capabilities.brain_enabled;
  }
  return Boolean(info.brain_enabled);
}

export function isSshTunnelEnabled(info: ServerInfo | null | undefined): boolean {
  if (!info) return true;
  if (typeof info.capabilities?.ssh_tunnel_enabled === 'boolean') {
    return info.capabilities.ssh_tunnel_enabled;
  }
  return true;
}

export function getSupportedDrivers(info: ServerInfo | null | undefined): string[] {
  const drivers = info?.capabilities?.supported_drivers;
  if (Array.isArray(drivers) && drivers.length > 0) {
    return drivers;
  }
  return ['incus'];
}

export function getPreviewWildcardDomain(info: ServerInfo | null | undefined): string {
  return (info?.capabilities?.preview_wildcard_domain || '').trim();
}
