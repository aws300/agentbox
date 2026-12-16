import type { Component } from 'solid-js';
import { Show } from 'solid-js';
import type { SubmitError } from '@/lib/createSubmit';
import { t } from '@/stores/i18n';
import { Button } from './Button';
import { Icon } from './Icon';

interface FailedProps {
  /** The failure, or `undefined`, when nothing is drawn. */
  error: SubmitError | undefined;
  /** What "Try again" runs. */
  onRetry: () => void;
}

/**
 * Failed: a request's failure, said where the reader is looking, with "Try again".
 *
 *     const save = createSubmit(…);
 *     <Failed error={save.error()} onRetry={save.retry} />      // above the button that sent it
 *     <Button loading={save.busy()} onClick={save.run}>Save</Button>
 *
 * The title says which failure it is: "Could not reach the server" when none answered (`code`
 * is `unavailable`), "This did not go through" when one refused, with its message under it. It
 * goes when the request is sent again (`createSubmit` clears its error then), and the button
 * that sent it is busy meanwhile. Nothing the reader typed is lost (`docs/principles.md`, 9).
 */
export const Failed: Component<FailedProps> = (props) => (
  <Show when={props.error}>
    {(error) => (
      <div role="alert" class="surface-card flex flex-wrap items-center gap-3 rounded-3xl p-4 text-sm">
        <Icon name="priority_high" class="shrink-0 text-fail-ink" />
        <div class="min-w-0 flex-1 basis-48">
          <p class="font-semibold text-ink">
            {error().code === 'unavailable' ? t('failed.offline') : t('failed.refused')}
          </p>
          <p class="text-ink-2">{error().code === 'unavailable' ? t('failed.offlineHint') : error().message}</p>
        </div>
        <Button onClick={props.onRetry} faceClass="h-11 rounded-full bg-fill-2 px-4 text-sm font-semibold text-ink">
          {t('failed.retry')}
        </Button>
      </div>
    )}
  </Show>
);
