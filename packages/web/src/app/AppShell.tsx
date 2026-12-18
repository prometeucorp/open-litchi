import type { ReactNode } from 'react';
import {
  Bot,
  Box,
  Brain,
  FolderGit2,
  GitBranch,
  KeyRound,
  Menu,
  Moon,
  Server,
  Settings,
  Sparkles,
  Sun,
  X,
  Zap,
} from 'lucide-react';
import type { ServerInfo } from '../shared/types/server';
import { useTheme } from '../shared/lib/theme';
import { Button, StatusDot, type StatusTone } from '../shared/components/ui';
import type { NavSection } from './router';

function LitchiMark() {
  return (
    <svg viewBox="0 0 24 24" fill="none" className="h-4 w-4" aria-hidden="true">
      <path
        d="M12 3.2L19.2 8.2V15.8L12 20.8L4.8 15.8V8.2L12 3.2Z"
        stroke="currentColor"
        strokeWidth="1.9"
        strokeLinejoin="round"
      />
      <circle cx="12" cy="12" r="2.75" fill="currentColor" />
    </svg>
  );
}

interface NavItemDef {
  id: NavSection;
  label: string;
  icon: typeof Box;
  attention?: boolean;
  pulse?: boolean;
  dotTone?: StatusTone;
  accentActive?: boolean;
}

export interface AppShellProps {
  activeSection: NavSection;
  autonomousEnabled: boolean;
  autonomousNeedsAttention: boolean;
  brainEnabled?: boolean;
  brainUnreadCount?: number;
  brainPendingOverseeCount?: number;
  brainLiveConnected?: boolean;
  serverInfo: ServerInfo | null;
  hasAuthToken: boolean;
  mobileMenuOpen: boolean;
  bannerError: string | null;
  bannerNotice: string | null;
  hideMobileTopBar?: boolean;
  onSelectSection: (section: NavSection) => void;
  onOpenAuth: () => void;
  onOpenMobileMenu: () => void;
  onCloseMobileMenu: () => void;
  onDismissError: () => void;
  onDismissNotice: () => void;
  children: ReactNode;
}

export function AppShell({
  activeSection,
  autonomousEnabled,
  autonomousNeedsAttention,
  brainEnabled = false,
  brainUnreadCount = 0,
  brainPendingOverseeCount = 0,
  brainLiveConnected = false,
  serverInfo,
  hasAuthToken,
  mobileMenuOpen,
  bannerError,
  bannerNotice,
  hideMobileTopBar = false,
  onSelectSection,
  onOpenAuth,
  onOpenMobileMenu,
  onCloseMobileMenu,
  onDismissError,
  onDismissNotice,
  children,
}: AppShellProps) {
  const { theme, toggleTheme } = useTheme();

  const hubNavItems: NavItemDef[] = [
    { id: 'environments', label: 'Environments', icon: Box },
    { id: 'projects', label: 'Projects', icon: FolderGit2 },
    { id: 'fleet', label: 'Fleet', icon: Server },
  ];

  const autonomousNavItems: NavItemDef[] = autonomousEnabled
    ? [
        {
          id: 'runs',
          label: 'Control Tower · Runs',
          icon: Bot,
          attention: autonomousNeedsAttention,
        },
        { id: 'automations', label: 'Automations', icon: Zap },
      ]
    : [];

  const hasBrainAttention = brainPendingOverseeCount > 0 || brainUnreadCount > 0;
  const brainNavItems: NavItemDef[] = brainEnabled
    ? [
        {
          id: 'brain',
          label:
            brainPendingOverseeCount > 0
              ? `Brain · Threads & Oversee (${brainPendingOverseeCount} pending)`
              : brainUnreadCount > 0
                ? `Brain · Threads & Oversee (${brainUnreadCount} new)`
                : brainLiveConnected
                  ? 'Brain · Threads & Oversee (Live)'
                  : 'Brain · Threads & Oversee',
          icon: Brain,
          attention: hasBrainAttention,
          pulse: hasBrainAttention,
          dotTone:
            brainPendingOverseeCount > 0
              ? 'attention'
              : brainUnreadCount > 0
                ? 'info'
                : brainLiveConnected
                  ? 'success'
                  : undefined,
          accentActive: true,
        },
        {
          id: 'brain_circuits',
          label: 'Brain · Circuits',
          icon: GitBranch,
          accentActive: true,
        },
        {
          id: 'brain_studio',
          label: 'Brain · Persona & Agents',
          icon: Sparkles,
          accentActive: true,
        },
      ]
    : [];

  const versionLabel = serverInfo?.version || 'v2.0.0';
  const versionTitle = [
    `Open Litchi ${versionLabel}`,
    serverInfo?.commit && serverInfo.commit !== 'none'
      ? `commit ${serverInfo.commit.slice(0, 7)}`
      : '',
    serverInfo?.build_date && serverInfo.build_date !== 'unknown'
      ? serverInfo.build_date
      : '',
    autonomousEnabled ? 'Hub + Control Tower' : 'Environment Hub',
  ]
    .filter(Boolean)
    .join(' · ');

  const renderNavButton = (item: NavItemDef) => {
    const Icon = item.icon;
    const isActive = activeSection === item.id;
    return (
      <div key={item.id} className="group/nav relative">
        <button
          type="button"
          onClick={() => {
            onSelectSection(item.id);
            onCloseMobileMenu();
          }}
          aria-label={item.label}
          aria-current={isActive ? 'page' : undefined}
          className={`relative flex h-9 w-9 items-center justify-center rounded-lg border transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 ${
            isActive
              ? item.accentActive
                ? 'border-accent/35 bg-accent-soft text-accent'
                : 'border-line bg-elevated text-ink'
              : 'border-transparent text-ink-muted hover:bg-elevated/60 hover:text-ink'
          }`}
        >
          <Icon className="h-[18px] w-[18px]" strokeWidth={isActive ? 2 : 1.75} />
          {item.attention ? (
            <span className="absolute right-1.5 top-1.5">
              <StatusDot
                tone={item.dotTone ?? 'attention'}
                pulse={item.pulse ?? item.dotTone !== 'info'}
                size="sm"
              />
            </span>
          ) : item.dotTone ? (
            <span className="absolute right-1.5 top-1.5">
              <StatusDot tone={item.dotTone} size="sm" />
            </span>
          ) : null}
        </button>

        <span
          role="tooltip"
          className="pointer-events-none absolute left-full top-1/2 z-50 ml-2.5 -translate-y-1/2 whitespace-nowrap rounded-md border border-line bg-surface px-2 py-1 text-[11.5px] font-medium text-ink opacity-0 shadow-popover transition-opacity duration-100 group-hover/nav:opacity-100"
        >
          {item.label}
        </span>
      </div>
    );
  };

  const slimRail = (
    <div className="flex h-full w-14 shrink-0 flex-col items-center border-r border-line-subtle bg-rail py-3">
      {/* Brand Mark -> Hub Environments */}
      <button
        type="button"
        onClick={() => {
          onSelectSection('environments');
          onCloseMobileMenu();
        }}
        title="Open Litchi — Environment Hub"
        aria-label="Open Litchi"
        className="flex h-8 w-8 items-center justify-center rounded-lg bg-accent text-accent-fg shadow-xs transition-colors cursor-pointer hover:bg-accent-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 focus-visible:ring-offset-2 focus-visible:ring-offset-rail"
      >
        <LitchiMark />
      </button>

      {/* Primary Navigation: Layer 1 (Top) | Divider | Layer 2 (Conditional) */}
      <nav
        className="mt-4 flex flex-1 flex-col items-center gap-1"
        aria-label="Primary navigation"
      >
        {/* Layer 1 — Environment Hub */}
        {hubNavItems.map(renderNavButton)}

        {/* Layer 2 — Autonomous Control Tower (only rendered when autonomous_enabled === true) */}
        {autonomousNavItems.length > 0 && (
          <>
            <div
              className="my-2 flex w-7 flex-col items-center gap-1"
              aria-hidden="true"
              title="Autonomous Control Tower"
            >
              <span className="h-px w-full bg-line" />
              <span className="font-mono text-[8.5px] font-semibold uppercase tracking-wider text-ink-muted select-none">
                Auto
              </span>
            </div>
            {autonomousNavItems.map(renderNavButton)}
          </>
        )}

        {/* Layer 3 — Brain Core (only rendered when brain_enabled === true) */}
        {brainNavItems.length > 0 && (
          <>
            <div
              className="my-2 flex w-7 flex-col items-center gap-1"
              aria-hidden="true"
              title="Brain Core"
            >
              <span className="h-px w-full bg-line" />
              <span className="font-mono text-[8.5px] font-semibold uppercase tracking-wider text-ink-muted select-none">
                Brain
              </span>
            </div>
            {brainNavItems.map(renderNavButton)}
          </>
        )}
      </nav>

      {/* Footer Controls */}
      <div className="flex flex-col items-center gap-1.5 pt-2">
        {renderNavButton({ id: 'settings', label: 'Settings', icon: Settings })}

        {/* Theme Toggle */}
        <div className="group/tip relative">
          <button
            type="button"
            onClick={toggleTheme}
            aria-label={theme === 'dark' ? 'Switch to light theme' : 'Switch to dark theme'}
            className="flex h-8 w-8 items-center justify-center rounded-lg text-ink-muted transition-colors cursor-pointer hover:bg-elevated hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
          >
            {theme === 'dark' ? <Sun className="h-4 w-4" /> : <Moon className="h-4 w-4" />}
          </button>
          <span
            role="tooltip"
            className="pointer-events-none absolute left-full top-1/2 z-50 ml-2.5 -translate-y-1/2 whitespace-nowrap rounded-md border border-line bg-surface px-2 py-1 text-[11.5px] font-medium text-ink opacity-0 shadow-popover transition-opacity duration-100 group-hover/tip:opacity-100"
          >
            {theme === 'dark' ? 'Light theme' : 'Dark theme'}
          </span>
        </div>

        {/* Access / Token */}
        <div className="group/tip relative">
          <button
            type="button"
            onClick={() => {
              onOpenAuth();
              onCloseMobileMenu();
            }}
            aria-label="Access settings"
            className="relative flex h-8 w-8 items-center justify-center rounded-lg text-ink-muted transition-colors cursor-pointer hover:bg-elevated hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
          >
            <KeyRound className="h-4 w-4" />
            {hasAuthToken && (
              <span className="absolute right-1.5 top-1.5">
                <StatusDot tone="success" size="sm" />
              </span>
            )}
          </button>
          <span
            role="tooltip"
            className="pointer-events-none absolute left-full top-1/2 z-50 ml-2.5 -translate-y-1/2 whitespace-nowrap rounded-md border border-line bg-surface px-2 py-1 text-[11.5px] font-medium text-ink opacity-0 shadow-popover transition-opacity duration-100 group-hover/tip:opacity-100"
          >
            Access
          </span>
        </div>

        <span
          title={versionTitle}
          className="mt-0.5 max-w-[48px] truncate font-mono text-[9.5px] text-ink-muted select-none"
        >
          {versionLabel}
        </span>
      </div>
    </div>
  );

  return (
    <div className="flex h-screen w-screen overflow-hidden bg-canvas text-ink">
      {/* Desktop Rail */}
      <aside className="hidden h-full shrink-0 lg:flex">{slimRail}</aside>

      {/* Mobile Rail Slide-Over */}
      {mobileMenuOpen && (
        <div className="fixed inset-0 z-40 flex lg:hidden">
          <div
            className="fixed inset-0 bg-backdrop backdrop-blur-[2px]"
            onClick={onCloseMobileMenu}
          />
          <aside className="relative z-10 flex h-full shadow-elevated">{slimRail}</aside>
        </div>
      )}

      {/* Main Workspace */}
      <div className="flex min-w-0 flex-1 flex-col overflow-hidden bg-canvas">
        {bannerError && (
          <div className="flex shrink-0 items-center justify-between gap-2 border-b border-status-danger/35 bg-status-danger-soft px-4 py-2 text-[12.5px] text-status-danger">
            <span className="truncate">{bannerError}</span>
            <button
              type="button"
              onClick={onDismissError}
              className="rounded p-0.5 text-status-danger hover:bg-status-danger/15 cursor-pointer"
              aria-label="Dismiss error"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        )}

        {bannerNotice && (
          <div className="flex shrink-0 items-center justify-between gap-2 border-b border-status-info/30 bg-status-info-soft px-4 py-2 text-[12.5px] text-status-info">
            <span className="truncate">{bannerNotice}</span>
            <button
              type="button"
              onClick={onDismissNotice}
              className="rounded p-0.5 text-status-info hover:bg-status-info/15 cursor-pointer"
              aria-label="Dismiss notice"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        )}

        {!hideMobileTopBar && (
          <div className="flex h-12 shrink-0 items-center justify-between border-b border-line-subtle bg-canvas px-3 lg:hidden">
            <Button
              variant="secondary"
              size="xs"
              onClick={onOpenMobileMenu}
              icon={<Menu className="h-4 w-4" />}
            >
              Menu
            </Button>
            <span className="text-[13px] font-semibold text-ink">Open Litchi</span>
          </div>
        )}

        <div className="flex min-h-0 flex-1 flex-col overflow-hidden">{children}</div>
      </div>
    </div>
  );
}
