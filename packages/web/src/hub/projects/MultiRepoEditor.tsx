import { FolderGit2, Plus, Star, Trash2 } from 'lucide-react';
import { Badge, Button, Field, Input, Select } from '../../shared/components/ui';
import type { ProjectRepo } from '../types';

export interface MultiRepoEditorProps {
  repos: ProjectRepo[];
  workspaceEntry: 'primary' | 'workspace';
  onChangeRepos: (next: ProjectRepo[]) => void;
  onChangeWorkspaceEntry: (next: 'primary' | 'workspace') => void;
}

export function MultiRepoEditor({
  repos,
  workspaceEntry,
  onChangeRepos,
  onChangeWorkspaceEntry,
}: MultiRepoEditorProps) {
  const handleAdd = () => {
    const idx = repos.length + 1;
    onChangeRepos([
      ...repos,
      {
        name: repos.length === 0 ? 'app' : `repo-${idx}`,
        url: '',
        default_branch: 'main',
        primary: repos.length === 0,
      },
    ]);
  };

  const handleUpdate = (index: number, patch: Partial<ProjectRepo>) => {
    onChangeRepos(repos.map((r, i) => (i === index ? { ...r, ...patch } : r)));
  };

  const handleSetPrimary = (index: number) => {
    onChangeRepos(repos.map((r, i) => ({ ...r, primary: i === index })));
  };

  const handleRemove = (index: number) => {
    const next = repos.filter((_, i) => i !== index);
    if (next.length > 0 && !next.some((r) => r.primary)) {
      next[0] = { ...next[0], primary: true };
    }
    onChangeRepos(next);
  };

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 className="text-[13px] font-semibold text-ink">Repositories</h3>
          <p className="text-[12px] text-ink-secondary">
            Cloned into <code className="font-mono text-ink">/workspace/&lt;name&gt;</code>{' '}
            (synced to <code className="font-mono text-ink">repos[].branch</code> in{' '}
            <code className="font-mono text-ink">litchi.yaml</code> v2).
          </p>
        </div>

        <Button
          variant="secondary"
          size="xs"
          icon={<Plus className="h-3.5 w-3.5" />}
          onClick={handleAdd}
        >
          Add repository
        </Button>
      </div>

      {repos.length === 0 ? (
        <div className="rounded-xl border border-dashed border-line bg-surface/50 px-4 py-5 text-center text-[12.5px] text-ink-muted">
          No repositories listed yet. Click <span className="font-medium text-ink">Add repository</span>{' '}
          to configure single- or multi-repo clones.
        </div>
      ) : (
        <div className="space-y-2.5">
          {repos.map((repo, idx) => (
            <div
              key={idx}
              className="rounded-xl border border-line bg-surface p-3.5 space-y-2.5"
            >
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-2">
                  <FolderGit2 className="h-3.5 w-3.5 text-ink-muted" />
                  <span className="font-mono text-[12px] font-medium text-ink">
                    /workspace/{repo.path?.trim() || repo.name.trim() || 'repo'}
                  </span>
                  {repo.primary && (
                    <Badge tone="info" size="sm">
                      Primary
                    </Badge>
                  )}
                </div>

                <div className="flex items-center gap-1">
                  {repos.length > 1 && !repo.primary && (
                    <Button
                      variant="ghost"
                      size="xs"
                      onClick={() => handleSetPrimary(idx)}
                      icon={<Star className="h-3 w-3" />}
                    >
                      Set primary
                    </Button>
                  )}
                  <Button
                    variant="ghost"
                    size="xs"
                    iconOnly
                    onClick={() => handleRemove(idx)}
                    aria-label={`Remove repository ${repo.name}`}
                    className="hover:text-status-danger"
                    icon={<Trash2 className="h-3.5 w-3.5" />}
                  />
                </div>
              </div>

              <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-6">
                <Field label="Folder name" htmlFor={`repo-name-${idx}`} className="sm:col-span-2">
                  <Input
                    id={`repo-name-${idx}`}
                    type="text"
                    mono
                    value={repo.name}
                    onChange={(e) => handleUpdate(idx, { name: e.target.value })}
                    placeholder="api"
                  />
                </Field>
                <Field label="Git URL" htmlFor={`repo-url-${idx}`} className="sm:col-span-3">
                  <Input
                    id={`repo-url-${idx}`}
                    type="text"
                    mono
                    value={repo.url}
                    onChange={(e) => handleUpdate(idx, { url: e.target.value })}
                    placeholder="https://github.com/org/api.git"
                  />
                </Field>
                <Field label="Branch" htmlFor={`repo-branch-${idx}`} className="sm:col-span-1">
                  <Input
                    id={`repo-branch-${idx}`}
                    type="text"
                    mono
                    value={repo.default_branch}
                    onChange={(e) => handleUpdate(idx, { default_branch: e.target.value })}
                    placeholder="main"
                  />
                </Field>
              </div>
            </div>
          ))}
        </div>
      )}

      {repos.length > 1 && (
        <Field
          label="Default workspace root (workspace.entry)"
          htmlFor="project-workspace-entry"
          hint="Primary opens remote editors in the primary repository; Workspace opens /workspace across all repos with a shared local git root."
        >
          <Select
            id="project-workspace-entry"
            value={workspaceEntry}
            onChange={(e) =>
              onChangeWorkspaceEntry(e.target.value === 'workspace' ? 'workspace' : 'primary')
            }
          >
            <option value="primary">Primary repository (/workspace/&lt;primary&gt;)</option>
            <option value="workspace">Shared root (/workspace across all repos)</option>
          </Select>
        </Field>
      )}
    </div>
  );
}
