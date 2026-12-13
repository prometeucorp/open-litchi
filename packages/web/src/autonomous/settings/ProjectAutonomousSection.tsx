import { useMemo } from 'react';
import { Bot } from 'lucide-react';
import { splitTopLevelBlocks } from '../../hub/projects/BlueprintYamlSync';
import { Field, Textarea } from '../../shared/components/ui';
import type { CLIAdapter } from '../types';

const AGENT_OPTIONS: ReadonlyArray<{ id: CLIAdapter; label: string }> = [
  { id: 'claude-code', label: 'Claude Code' },
  { id: 'antigravity', label: 'Antigravity' },
  { id: 'codex', label: 'Codex' },
  { id: 'opencode', label: 'OpenCode' },
];

interface AgentBlockConfig {
  defaultCli: CLIAdapter;
  browser: boolean;
  instructions: string;
}

function normalizeCli(raw: string): CLIAdapter {
  const lower = raw.trim().toLowerCase();
  if (lower === 'agy' || lower === 'antigravity') return 'antigravity';
  if (lower === 'codex') return 'codex';
  if (lower === 'opencode') return 'opencode';
  return 'claude-code';
}

function parseAgentBlock(yaml: string): AgentBlockConfig {
  const cfg: AgentBlockConfig = { defaultCli: 'claude-code', browser: true, instructions: '' };
  const agentBlock = splitTopLevelBlocks(yaml).find((b) => b.key === 'agent');
  if (!agentBlock) return cfg;

  const lines = agentBlock.lines.slice(1);
  for (let i = 0; i < lines.length; i++) {
    const trimmed = lines[i].trim();
    const m = trimmed.match(/^([a-zA-Z0-9_-]+)\s*:\s*(.*)$/);
    if (!m) continue;
    const key = m[1].toLowerCase();
    const val = m[2].trim();
    if (key === 'default_cli' && val) {
      cfg.defaultCli = normalizeCli(val.replace(/^['"]|['"]$/g, ''));
    } else if (key === 'browser') {
      cfg.browser = val.toLowerCase() !== 'false';
    } else if (key === 'instructions') {
      if (val === '|' || val === '|-' || val === '>' || val === '>-') {
        const body: string[] = [];
        for (let j = i + 1; j < lines.length; j++) {
          const line = lines[j];
          const ind = line.length - line.trimStart().length;
          if (line.trim() && ind <= 2) break;
          body.push(line.replace(/^ {4}/, ''));
        }
        cfg.instructions = body.join('\n').trimEnd();
      } else {
        cfg.instructions = val.replace(/^['"]|['"]$/g, '');
      }
    }
  }
  return cfg;
}

function applyAgentBlockToYaml(yaml: string, cfg: AgentBlockConfig): string {
  const blocks = splitTopLevelBlocks(yaml);
  const nextLines: string[] = [
    'agent:',
    `  default_cli: ${cfg.defaultCli}`,
    `  browser: ${cfg.browser ? 'true' : 'false'}`,
  ];
  const instr = cfg.instructions.replace(/\s+$/, '');
  if (instr.trim()) {
    if (instr.includes('\n')) {
      nextLines.push('  instructions: |');
      for (const l of instr.split('\n')) {
        nextLines.push(l.length > 0 ? `    ${l}` : '');
      }
    } else {
      nextLines.push(`  instructions: ${JSON.stringify(instr.trim())}`);
    }
  }

  let replaced = false;
  const outBlocks: string[][] = [];
  for (const b of blocks) {
    if (b.key === 'agent') {
      replaced = true;
      outBlocks.push(nextLines);
    } else {
      const cleaned = [...b.lines];
      while (cleaned.length > 0 && cleaned[cleaned.length - 1].trim() === '') cleaned.pop();
      if (cleaned.length > 0) outBlocks.push(cleaned);
    }
  }
  if (!replaced) outBlocks.push(nextLines);
  return `${outBlocks.map((b) => b.join('\n')).join('\n')}\n`;
}

export interface ProjectAutonomousSectionProps {
  yaml: string;
  onChangeYaml: (nextYaml: string) => void;
}

export function ProjectAutonomousSection({ yaml, onChangeYaml }: ProjectAutonomousSectionProps) {
  const cfg = useMemo(() => parseAgentBlock(yaml), [yaml]);

  const update = (patch: Partial<AgentBlockConfig>) => {
    onChangeYaml(applyAgentBlockToYaml(yaml, { ...cfg, ...patch }));
  };

  return (
    <div className="space-y-4">
      <div className="flex items-center gap-2">
        <Bot className="h-4 w-4 text-ink-muted" />
        <div>
          <h3 className="text-[13px] font-semibold text-ink">
            Autonomous Defaults (Control Tower)
          </h3>
          <p className="text-[12px] text-ink-secondary">
            Used only when launching headless Autonomous Runs — ignored by pure Environment Hub
            workspaces.
          </p>
        </div>
      </div>

      <Field label="Default agent CLI">
        <div
          role="radiogroup"
          aria-label="Default agent CLI"
          className="grid grid-cols-2 gap-1 rounded-lg border border-line bg-rail p-1 sm:grid-cols-4"
        >
          {AGENT_OPTIONS.map((agent) => {
            const active = cfg.defaultCli === agent.id;
            return (
              <button
                key={agent.id}
                type="button"
                role="radio"
                aria-checked={active}
                onClick={() => update({ defaultCli: agent.id })}
                className={`rounded-md px-2.5 py-1.5 text-[12.5px] font-medium transition-colors cursor-pointer ${
                  active
                    ? 'bg-elevated text-ink shadow-2xs'
                    : 'text-ink-secondary hover:text-ink'
                }`}
              >
                {agent.label}
              </button>
            );
          })}
        </div>
      </Field>

      <label className="inline-flex cursor-pointer items-center gap-2 text-[12.5px] text-ink-secondary">
        <input
          type="checkbox"
          checked={cfg.browser}
          onChange={(e) => update({ browser: e.target.checked })}
          className="h-3.5 w-3.5 accent-accent cursor-pointer"
        />
        <span>Launch headless Playwright browser &amp; VNC display on demand during runs</span>
      </label>

      <Field
        label="Agent instructions"
        htmlFor="proj-auto-instructions"
        hint="Persistent guidelines appended to autonomous runs in this project."
      >
        <Textarea
          id="proj-auto-instructions"
          rows={3}
          value={cfg.instructions}
          onChange={(e) => update({ instructions: e.target.value })}
          placeholder="e.g. Run unit tests before opening a pull request."
        />
      </Field>
    </div>
  );
}
