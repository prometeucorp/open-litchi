import { useState } from 'react';
import { Activity, Folder, RotateCw } from 'lucide-react';
import { Badge, Button, StatusDot, type StatusTone } from '../../shared/components/ui';
import type { EnvironmentService } from '../types';

export interface ServicesHealthCardProps {
  services: EnvironmentService[];
  canRestart: boolean;
  onRestartService: (serviceName: string) => Promise<void>;
}

function serviceTone(status: string): StatusTone {
  if (status === 'healthy') return 'success';
  if (status === 'starting') return 'info';
  if (status === 'unhealthy') return 'danger';
  return 'neutral';
}

function serviceLabel(status: string): string {
  if (status === 'healthy') return 'Healthy';
  if (status === 'starting') return 'Starting';
  if (status === 'unhealthy') return 'Unhealthy';
  return 'Stopped';
}

export function ServicesHealthCard({
  services,
  canRestart,
  onRestartService,
}: ServicesHealthCardProps) {
  const [restartingName, setRestartingName] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  const handleRestart = async (name: string) => {
    setRestartingName(name);
    setError(null);
    try {
      await onRestartService(name);
    } catch (err) {
      setError(err instanceof Error ? err.message : `Failed to restart ${name}.`);
    } finally {
      setRestartingName(null);
    }
  };

  return (
    <section className="rounded-xl border border-line bg-surface">
      <div className="flex items-center justify-between gap-2 border-b border-line-subtle px-4 py-3">
        <div className="flex items-center gap-2">
          <Activity className="h-3.5 w-3.5 text-ink-muted" />
          <h3 className="text-[13px] font-semibold tracking-tight text-ink">Services</h3>
        </div>
        <span className="font-mono text-[11px] text-ink-muted tabular-nums">
          {services.length}
        </span>
      </div>

      {error && (
        <div className="mx-4 mt-3 rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2 text-[12px] text-status-danger">
          {error}
        </div>
      )}

      {services.length === 0 ? (
        <div className="px-4 py-6 text-center text-[12.5px] text-ink-muted">
          No managed services defined in <code className="font-mono text-ink-secondary">litchi.yaml</code>.
        </div>
      ) : (
        <div className="divide-y divide-line-subtle">
          {services.map((svc) => (
            <div
              key={`${svc.name}-${svc.port}`}
              className="flex flex-wrap items-center justify-between gap-3 px-4 py-3"
            >
              <div className="min-w-0 space-y-1">
                <div className="flex flex-wrap items-center gap-2">
                  <StatusDot
                    tone={serviceTone(svc.status)}
                    pulse={svc.status === 'starting'}
                    size="sm"
                  />
                  <span className="font-mono text-[12.5px] font-medium text-ink">{svc.name}</span>
                  {svc.port > 0 && (
                    <Badge tone="neutral" size="sm" mono>
                      :{svc.port}
                    </Badge>
                  )}
                  <Badge tone={serviceTone(svc.status)} size="sm">
                    {serviceLabel(svc.status)}
                  </Badge>
                  {svc.preview && (
                    <Badge tone="info" size="sm">
                      Preview
                    </Badge>
                  )}
                </div>

                {(svc.workdir || svc.ready_url) && (
                  <div className="flex flex-wrap items-center gap-x-3 gap-y-0.5 pl-3.5 font-mono text-[11px] text-ink-muted">
                    {svc.workdir && (
                      <span className="inline-flex items-center gap-1">
                        <Folder className="h-3 w-3" />
                        {svc.workdir}
                      </span>
                    )}
                    {svc.ready_url && <span className="truncate">{svc.ready_url}</span>}
                  </div>
                )}
              </div>

              <Button
                variant="ghost"
                size="xs"
                disabled={!canRestart || restartingName !== null}
                loading={restartingName === svc.name}
                onClick={() => void handleRestart(svc.name)}
                icon={<RotateCw className="h-3 w-3" />}
              >
                Restart
              </Button>
            </div>
          ))}
        </div>
      )}
    </section>
  );
}
