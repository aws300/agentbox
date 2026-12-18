import type { Component } from 'solid-js';
import { For, Show, createSignal } from 'solid-js';
import type { Artifact } from '@/api/types';
import { Button } from '@/components/ui/Button';
import { tw } from '@/lib/cn';
import { createSubmit } from '@/lib/createSubmit';
import { t } from '@/stores/i18n';
import { loadArtifact, saveArtifact, type LoadedArtifact } from './artifacts';
import { formatBytes, isImage, safeLink, type BoxRow } from './model';
import { OpenBoxes } from './OpenBoxes';

/** The quiet pill: a secondary action's face. `tw`, so the build renames a class held in a constant. */
const QUIET = tw`h-11 rounded-full bg-fill-2 px-4 text-sm font-semibold text-ink`;

/**
 * An image the agent showed. Its box has its shape before its pixels (`docs/principles.md`,
 * 1.7): a plate while the bytes are read, the picture in the same box after. The read starts
 * when the tile appears, since the picture is what the tile is; a failed read says so in the
 * box, with "Try again". A press opens it large.
 */
const ImageTile: Component<{ artifact: Artifact; onOpen: (file: LoadedArtifact, trigger: HTMLElement) => void }> = (props) => {
  const [file, setFile] = createSignal<LoadedArtifact | undefined>(undefined);
  const read = createSubmit(async () => {
    setFile(await loadArtifact(props.artifact));
  });
  read.run();
  const save = createSubmit(async () => saveArtifact(await loadArtifact(props.artifact)));

  return (
    <figure class="flex flex-col gap-2">
      <Show
        when={file()}
        fallback={
          <Show
            when={read.error()}
            fallback={<div aria-hidden="true" class="skel-sheen aspect-video w-full rounded-2xl bg-fill-2" />}
          >
            <div role="alert" class="flex aspect-video w-full flex-col items-center justify-center gap-2 rounded-2xl bg-fill p-3 text-center text-sm text-ink-2">
              <p>{t('artifacts.imageFailed')}</p>
              <Button onClick={read.retry} faceClass={QUIET}>
                {t('failed.retry')}
              </Button>
            </div>
          </Show>
        }
      >
        {(shown) => (
          <button
            type="button"
            class="press block aspect-video w-full cursor-zoom-in overflow-hidden rounded-2xl bg-fill"
            aria-label={t('artifacts.enlarge').replace('{name}', props.artifact.name)}
            onClick={(event) => props.onOpen(shown(), event.currentTarget)}
          >
            <img src={shown().url} alt={props.artifact.name} class="size-full object-contain" />
          </button>
        )}
      </Show>
      <figcaption class="flex items-center gap-2">
        <span class="min-w-0 flex-1 truncate text-sm text-ink-2" title={props.artifact.name}>
          {props.artifact.name}
        </span>
        <Button loading={save.busy()} onClick={save.run} faceClass={QUIET}>
          <span aria-hidden="true">{t('artifacts.downloadShort')}</span>
          <span class="sr-only">{t('artifacts.download').replace('{name}', props.artifact.name)}</span>
        </Button>
      </figcaption>
      <Show when={save.error()}>
        <p role="alert" class="text-sm text-fail-ink">
          {t('artifacts.downloadFailed')}
        </p>
      </Show>
    </figure>
  );
};

/** Any other file: its name and size, and a button that reads it and saves it. */
const FileRow: Component<{ artifact: Artifact }> = (props) => {
  const save = createSubmit(async () => saveArtifact(await loadArtifact(props.artifact)));
  return (
    <div class="flex flex-col gap-1">
      <div class="flex items-center gap-3 rounded-2xl bg-fill p-2 pl-3">
        <div class="min-w-0 flex-1">
          <p class="truncate text-sm font-semibold text-ink" title={props.artifact.name}>
            {props.artifact.name}
          </p>
          <p class="text-xs text-ink-3">{formatBytes(props.artifact.sizeBytes)}</p>
        </div>
        <Button loading={save.busy()} onClick={save.run} faceClass={QUIET}>
          <span aria-hidden="true">{t('artifacts.downloadShort')}</span>
          <span class="sr-only">{t('artifacts.download').replace('{name}', props.artifact.name)}</span>
        </Button>
      </div>
      <Show when={save.error()}>
        <p role="alert" class="text-sm text-fail-ink">
          {t('artifacts.downloadFailed')}
        </p>
      </Show>
    </div>
  );
};

/**
 * The side panel: the link to watch the conversation's cloud browser, first and in the
 * strongest face, because it arrives before anything the browser shows; then what the agent
 * showed in this conversation, newest last.
 *
 * The watch link is agentbox's view page. It is safe to draw: it grants nothing by itself, the
 * page it opens asks the reader to sign in and confirm. It opens in a new tab with no opener,
 * and only an absolute http(s) address is ever put in the `href`.
 *
 * Under them stands what the conversation has open in agentbox (`OpenBoxes.tsx`), once it has
 * been started: the results are what the reader came for, the boxes are what they cost.
 *
 * The large view is a modal `<dialog>`: the platform's own, so Escape closes it, focus is held
 * inside it and goes back to the tile when it closes; a press on the backdrop and the "Close"
 * button close it too (`docs/principles.md`, 3.2).
 */
export const ArtifactPanel: Component<{
  artifacts: Artifact[];
  watchLink: string;
  /** The conversation exists on the server: only then can it have anything open. */
  started: boolean;
  conversationId: string;
  boxes: BoxRow[];
  running: boolean;
  boxesStale: boolean;
  onCloseBox: (boxId: string) => void;
  onRefreshBoxes: () => void;
}> = (props) => {
  const [large, setLarge] = createSignal<LoadedArtifact | undefined>(undefined);
  let dialog: HTMLDialogElement | undefined;
  const link = () => safeLink(props.watchLink);

  return (
    <aside class="squircle surface-card flex flex-col gap-4 rounded-card p-4 md:p-5" aria-labelledby="artifacts-title">
      <h2 id="artifacts-title" class="text-base font-semibold">
        {t('artifacts.title')}
      </h2>

      <Show when={link()}>
        {(href) => (
          <a
            href={href()}
            target="_blank"
            rel="noopener noreferrer"
            class="press flex min-h-12 items-center gap-2 rounded-2xl bg-ink px-4 py-3 text-sm font-semibold text-surface"
          >
            <span class="min-w-0 flex-1">{t('artifacts.watch')}</span>
            <span class="shrink-0 text-xs font-normal opacity-80">{t('artifacts.newTab')}</span>
          </a>
        )}
      </Show>

      <Show
        when={props.artifacts.length > 0}
        fallback={<p class="text-sm text-ink-2">{t('artifacts.empty')}</p>}
      >
        <div class="flex flex-col gap-4">
          <For each={props.artifacts} keyed={(artifact) => artifact.artifactId}>
            {(artifact) => (
              <Show when={isImage(artifact().mediaType)} fallback={<FileRow artifact={artifact()} />}>
                <ImageTile
                  artifact={artifact()}
                  onOpen={(file) => {
                    setLarge(file);
                    dialog?.showModal();
                  }}
                />
              </Show>
            )}
          </For>
        </div>
      </Show>

      <Show when={props.started}>
        <OpenBoxes
          conversationId={props.conversationId}
          boxes={props.boxes}
          running={props.running}
          stale={props.boxesStale}
          onClose={props.onCloseBox}
          onRefresh={props.onRefreshBoxes}
        />
      </Show>

      <dialog
        ref={(el) => (dialog = el)}
        class="m-auto max-h-[92dvh] max-w-[min(94vw,80rem)] rounded-card bg-surface p-0 text-ink backdrop:bg-[rgb(0_0_0/0.6)]"
        aria-label={large()?.name ?? t('artifacts.title')}
        onClick={(event) => {
          if (event.target === event.currentTarget) event.currentTarget.close();
        }}
        onClose={() => setLarge(undefined)}
      >
        {/* The dialog itself has no padding, so a press that lands on it is a press on the backdrop. */}
        <div class="flex flex-col gap-3 p-3">
          <div class="flex items-center gap-3">
            <p class="min-w-0 flex-1 truncate text-sm font-semibold">{large()?.name}</p>
            <Button onClick={() => dialog?.close()} faceClass={QUIET}>
              {t('artifacts.close')}
            </Button>
          </div>
          <Show when={large()}>{(file) => <img src={file().url} alt={file().name} class="max-h-[78dvh] w-auto max-w-full object-contain" />}</Show>
        </div>
      </dialog>
    </aside>
  );
};
