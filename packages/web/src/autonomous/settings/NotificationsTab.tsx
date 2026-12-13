import { useState, type FormEvent } from 'react';
import { Bell, CheckCircle2, Plus, Send, Trash2 } from 'lucide-react';
import {
  Badge,
  Button,
  Dialog,
  EmptyState,
  Field,
  Input,
  Select,
  StatusDot,
} from '../../shared/components/ui';
import type {
  CreateNotificationRequest,
  NotificationChannel,
  NotificationEventType,
  NotificationKind,
} from '../types';

const NOTIFICATION_EVENTS: Array<{ id: NotificationEventType; label: string }> = [
  { id: 'needs_human', label: 'Needs input' },
  { id: 'ready_for_review', label: 'Ready for review' },
  { id: 'failed', label: 'Failed' },
  { id: 'budget_exceeded', label: 'Budget limit' },
];

const EVENT_LABELS: Record<string, string> = {
  needs_human: 'Needs input',
  ready_for_review: 'Ready for review',
  failed: 'Failed',
  budget_exceeded: 'Budget limit',
};

const KIND_LABELS: Record<NotificationKind, string> = {
  discord: 'Discord',
  slack: 'Slack',
  telegram: 'Telegram',
  webhook: 'Webhook',
};

export interface NotificationsTabProps {
  notifications: NotificationChannel[];
  onCreateNotification: (req: CreateNotificationRequest) => Promise<void>;
  onDeleteNotification: (id: string) => Promise<void>;
  onTestNotification: (id: string) => Promise<void>;
}

export function NotificationsTab({
  notifications,
  onCreateNotification,
  onDeleteNotification,
  onTestNotification,
}: NotificationsTabProps) {
  const [addOpen, setAddOpen] = useState(false);
  const [name, setName] = useState('');
  const [kind, setKind] = useState<NotificationKind>('discord');
  const [botToken, setBotToken] = useState('');
  const [chatId, setChatId] = useState('');
  const [webhookUrl, setWebhookUrl] = useState('');
  const [webhookSecret, setWebhookSecret] = useState('');
  const [selectedEvents, setSelectedEvents] = useState<NotificationEventType[]>([
    'needs_human',
    'ready_for_review',
    'failed',
    'budget_exceeded',
  ]);
  const [enabled, setEnabled] = useState(true);
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);

  const [testingId, setTestingId] = useState<string | null>(null);
  const [testedOkId, setTestedOkId] = useState<string | null>(null);
  const [confirmDeleteId, setConfirmDeleteId] = useState<string | null>(null);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [listError, setListError] = useState<string | null>(null);

  const openAddDialog = () => {
    setName('');
    setKind('discord');
    setBotToken('');
    setChatId('');
    setWebhookUrl('');
    setWebhookSecret('');
    setSelectedEvents(['needs_human', 'ready_for_review', 'failed', 'budget_exceeded']);
    setEnabled(true);
    setFormError(null);
    setAddOpen(true);
  };

  const closeAddDialog = () => {
    if (saving) return;
    setAddOpen(false);
    setFormError(null);
  };

  const toggleEvent = (ev: NotificationEventType) => {
    setSelectedEvents((prev) =>
      prev.includes(ev) ? prev.filter((item) => item !== ev) : [...prev, ev],
    );
    if (formError) setFormError(null);
  };

  const handleCreate = async (e: FormEvent) => {
    e.preventDefault();
    if (!name.trim()) {
      setFormError('Enter a name for this channel.');
      return;
    }
    if (selectedEvents.length === 0) {
      setFormError('Select at least one event to trigger notifications.');
      return;
    }

    const config: Record<string, unknown> = {};
    if (kind === 'telegram') {
      if (!botToken.trim() || !chatId.trim()) {
        setFormError('Enter both the Telegram bot token and chat ID.');
        return;
      }
      config.bot_token = botToken.trim();
      config.chat_id = chatId.trim();
    } else if (kind === 'discord' || kind === 'slack') {
      if (!webhookUrl.trim()) {
        setFormError('Enter the webhook URL.');
        return;
      }
      config.webhook_url = webhookUrl.trim();
      config.url = webhookUrl.trim();
    } else {
      if (!webhookUrl.trim()) {
        setFormError('Enter the destination endpoint URL.');
        return;
      }
      config.url = webhookUrl.trim();
      if (webhookSecret.trim()) config.secret = webhookSecret.trim();
    }

    setSaving(true);
    setFormError(null);
    try {
      await onCreateNotification({
        name: name.trim(),
        kind,
        config,
        events: selectedEvents,
        enabled,
      });
      setAddOpen(false);
    } catch (err) {
      setFormError(err instanceof Error ? err.message : 'Failed to create notification channel.');
    } finally {
      setSaving(false);
    }
  };

  const handleTest = async (id: string) => {
    setTestingId(id);
    setListError(null);
    try {
      await onTestNotification(id);
      setTestedOkId(id);
      window.setTimeout(() => {
        setTestedOkId((cur) => (cur === id ? null : cur));
      }, 2400);
    } catch (err) {
      setListError(err instanceof Error ? err.message : 'Failed to send test notification.');
    } finally {
      setTestingId(null);
    }
  };

  const handleDelete = async (id: string) => {
    setDeletingId(id);
    setListError(null);
    try {
      await onDeleteNotification(id);
      setConfirmDeleteId(null);
    } catch (err) {
      setListError(err instanceof Error ? err.message : 'Failed to delete notification channel.');
    } finally {
      setDeletingId(null);
    }
  };

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-end justify-between gap-3">
        <div>
          <h2 className="text-[14.5px] font-semibold tracking-tight text-ink">
            Autonomous Notifications
          </h2>
          <p className="mt-0.5 text-[12.5px] text-ink-secondary">
            Receive alerts when an autonomous agent run needs input, is ready for review, fails, or
            hits a budget limit.
          </p>
        </div>

        <Button
          variant="primary"
          size="sm"
          icon={<Plus className="h-3.5 w-3.5" />}
          onClick={openAddDialog}
        >
          Add channel
        </Button>
      </div>

      {listError && (
        <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2 text-[12.5px] text-status-danger">
          {listError}
        </div>
      )}

      {notifications.length === 0 ? (
        <div className="rounded-xl border border-line bg-surface">
          <EmptyState
            compact
            icon={<Bell className="h-4 w-4" />}
            title="No notification channels yet"
            description="Connect Discord, Slack, Telegram, or a custom webhook for Control Tower run alerts."
            action={
              <Button
                variant="secondary"
                size="sm"
                icon={<Plus className="h-3.5 w-3.5" />}
                onClick={openAddDialog}
              >
                Add channel
              </Button>
            }
          />
        </div>
      ) : (
        <div className="divide-y divide-line-subtle overflow-hidden rounded-xl border border-line bg-surface">
          {notifications.map((chan) => {
            const isTesting = testingId === chan.id;
            const isTested = testedOkId === chan.id;
            const isConfirming = confirmDeleteId === chan.id;
            const isDeleting = deletingId === chan.id;

            return (
              <div
                key={chan.id}
                className="flex flex-wrap items-center justify-between gap-4 px-4 py-3.5 transition-colors hover:bg-elevated/35"
              >
                <div className="min-w-0 space-y-1.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <StatusDot
                      tone={chan.enabled ? 'success' : 'neutral'}
                      size="sm"
                      label={chan.enabled ? 'Enabled' : 'Disabled'}
                    />
                    <span className="truncate text-[13.5px] font-medium text-ink">{chan.name}</span>
                    <Badge size="sm" tone="neutral">
                      {KIND_LABELS[chan.kind] ?? chan.kind}
                    </Badge>
                    {!chan.enabled && (
                      <Badge size="sm" tone="paused">
                        Disabled
                      </Badge>
                    )}
                  </div>

                  <div className="flex flex-wrap items-center gap-1.5 pl-3.5">
                    {(chan.events || []).map((ev) => (
                      <span
                        key={ev}
                        className="rounded-md border border-line-subtle bg-rail px-1.5 py-0.5 text-[11px] text-ink-secondary"
                      >
                        {EVENT_LABELS[ev] ?? ev}
                      </span>
                    ))}
                  </div>
                </div>

                <div className="flex items-center gap-1.5">
                  <Button
                    variant="secondary"
                    size="xs"
                    loading={isTesting}
                    disabled={isDeleting}
                    icon={
                      isTested ? (
                        <CheckCircle2 className="h-3.5 w-3.5 text-status-success" />
                      ) : (
                        <Send className="h-3 w-3" />
                      )
                    }
                    onClick={() => void handleTest(chan.id)}
                  >
                    {isTested ? 'Sent' : 'Test'}
                  </Button>

                  {isConfirming ? (
                    <div className="flex items-center gap-1">
                      <Button
                        variant="ghost"
                        size="xs"
                        disabled={isDeleting}
                        onClick={() => setConfirmDeleteId(null)}
                      >
                        Cancel
                      </Button>
                      <Button
                        variant="danger"
                        size="xs"
                        loading={isDeleting}
                        onClick={() => void handleDelete(chan.id)}
                      >
                        Delete
                      </Button>
                    </div>
                  ) : (
                    <Button
                      variant="ghost"
                      size="xs"
                      iconOnly
                      aria-label={`Delete channel ${chan.name}`}
                      icon={<Trash2 className="h-3.5 w-3.5" />}
                      onClick={() => setConfirmDeleteId(chan.id)}
                    />
                  )}
                </div>
              </div>
            );
          })}
        </div>
      )}

      <Dialog
        open={addOpen}
        onClose={closeAddDialog}
        size="md"
        title="Add notification channel"
        description="Choose a destination and select which autonomous run events trigger alerts."
        footer={
          <>
            <Button variant="secondary" size="sm" onClick={closeAddDialog} disabled={saving}>
              Cancel
            </Button>
            <Button
              type="submit"
              form="add-notification-form"
              variant="primary"
              size="sm"
              loading={saving}
            >
              Add channel
            </Button>
          </>
        }
      >
        <form
          id="add-notification-form"
          onSubmit={(e) => void handleCreate(e)}
          className="space-y-4"
        >
          {formError && (
            <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2 text-[12.5px] text-status-danger">
              {formError}
            </div>
          )}

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field label="Channel name" htmlFor="notif-name" required>
              <Input
                id="notif-name"
                required
                value={name}
                onChange={(e) => {
                  setName(e.target.value);
                  if (formError) setFormError(null);
                }}
                placeholder="Engineering alerts"
                autoFocus
              />
            </Field>

            <Field label="Type" htmlFor="notif-kind">
              <Select
                id="notif-kind"
                value={kind}
                onChange={(e) => {
                  setKind(e.target.value as NotificationKind);
                  setFormError(null);
                }}
              >
                <option value="discord">Discord</option>
                <option value="slack">Slack</option>
                <option value="telegram">Telegram</option>
                <option value="webhook">Webhook</option>
              </Select>
            </Field>
          </div>

          {kind === 'telegram' ? (
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <Field label="Bot token" htmlFor="notif-tg-token" required>
                <Input
                  id="notif-tg-token"
                  type="password"
                  mono
                  required
                  value={botToken}
                  onChange={(e) => setBotToken(e.target.value)}
                  placeholder="123456:ABC-DEF..."
                  autoComplete="off"
                />
              </Field>
              <Field label="Chat ID" htmlFor="notif-tg-chat" required>
                <Input
                  id="notif-tg-chat"
                  mono
                  required
                  value={chatId}
                  onChange={(e) => setChatId(e.target.value)}
                  placeholder="987654321"
                />
              </Field>
            </div>
          ) : (
            <div className="space-y-3">
              <Field
                label={kind === 'webhook' ? 'Endpoint URL' : 'Webhook URL'}
                htmlFor="notif-webhook-url"
                required
              >
                <Input
                  id="notif-webhook-url"
                  type="url"
                  mono
                  required
                  value={webhookUrl}
                  onChange={(e) => setWebhookUrl(e.target.value)}
                  placeholder="https://..."
                />
              </Field>

              {kind === 'webhook' && (
                <Field
                  label="Signing secret"
                  htmlFor="notif-webhook-secret"
                  hint="Optional HMAC-SHA256 secret sent in the X-Litchi-Signature-256 header."
                >
                  <Input
                    id="notif-webhook-secret"
                    type="password"
                    mono
                    value={webhookSecret}
                    onChange={(e) => setWebhookSecret(e.target.value)}
                    placeholder="Optional"
                    autoComplete="off"
                  />
                </Field>
              )}
            </div>
          )}

          <Field label="Events">
            <div className="flex flex-wrap gap-2">
              {NOTIFICATION_EVENTS.map((ev) => {
                const checked = selectedEvents.includes(ev.id);
                return (
                  <label
                    key={ev.id}
                    className={`inline-flex cursor-pointer select-none items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-[12px] font-medium transition-colors ${
                      checked
                        ? 'border-line-strong bg-elevated text-ink'
                        : 'border-line bg-surface text-ink-secondary hover:border-line-strong hover:text-ink'
                    }`}
                  >
                    <input
                      type="checkbox"
                      checked={checked}
                      onChange={() => toggleEvent(ev.id)}
                      className="h-3.5 w-3.5 accent-accent cursor-pointer"
                    />
                    {ev.label}
                  </label>
                );
              })}
            </div>
          </Field>

          <label className="inline-flex cursor-pointer select-none items-center gap-2 text-[12.5px] text-ink-secondary hover:text-ink">
            <input
              type="checkbox"
              checked={enabled}
              onChange={(e) => setEnabled(e.target.checked)}
              className="h-3.5 w-3.5 accent-accent cursor-pointer"
            />
            <span>Enable channel immediately</span>
          </label>
        </form>
      </Dialog>
    </div>
  );
}
