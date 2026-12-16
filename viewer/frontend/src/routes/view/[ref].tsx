import { Match, Show, Switch, createEffect, createSignal, onCleanup, onSettled } from 'solid-js';
import { defineFileRoute } from '@solidjs/router/fs';
import { useParams } from '@solidjs/router';
import { viewerClient } from '@/api/client';
import { RpcError, errorReason } from '@/api/errors';
import type { Control, GetViewResponse } from '@/api/types';
import { Button } from '@/components/ui/Button';
import { Failed } from '@/components/ui/Failed';
import { DCV_SDK_PATH } from '@/config';
import { cn } from '@/lib/cn';
import { createSubmit } from '@/lib/createSubmit';
import { paths } from '@/router';
import { LOCALES, locale, t } from '@/stores/i18n';
import { afterBeat, createHeartbeat, type ControlNotice } from '@/view/heartbeat';
import { createSdkLoader, openLiveView, scaleFor, type DcvSdk, type LiveView } from '@/view/liveView';

/**
 * `/view/:ref`: the page a view link opens. A person confirms here that they want to see a
 * cloud browser, and then watches it, and may take it over.
 *
 * The link is not a capability. Opening this page, reloading it, or a chat application
 * fetching it for a preview asks the backend only what the link is for (`GetView`), which
 * consumes nothing. The link is redeemed by ONE thing, a press on "View browser"
 * (`ConfirmView`), by the signed-in reader the view was requested for, once.
 *
 * Signed out, the page's first call answers 401 and the transport sends the reader to sign in
 * and back to this address (`auth/transport.ts`); the skeleton stands meanwhile.
 *
 * What the page is at any moment is `phase`:
 *
 *   loading      what the link is for has not answered: plates in the card's lines
 *   ready        the confirmation card: the browser, its environment, until when, the button
 *   gone         the link cannot be redeemed (expired, used, someone else's): said, no retry
 *   connecting   redeemed; the stream is being opened in the stage
 *   live         the stream is connected; who drives, and the button that changes it
 *   ended        the stream closed after it had connected
 *   lost         redeemed, but the stream never connected; the link is spent, so no retry
 *   over         the browser itself has ended (stopped, idle, out of time): a heartbeat said so
 *   expired      this page was away so long that the server no longer knows it
 *
 * ── The heartbeat ──
 *
 * While the picture is on screen, and for as long as the reader holds the browser, the page
 * tells the server every 25 seconds that it is open (`view/heartbeat.ts`). A browser the
 * reader took over stays theirs only while that arrives; a page that is closed, or hidden for
 * more than two minutes, stops sending, and the server returns control to the agent. Each
 * answer says who drives now, and the page shows that, with a line that says why when the
 * reader did not choose it. A beat that fails is not an error of the reader's: nothing is
 * shown, and the next one is sent.
 *
 * ── The Live View address ──
 *
 * `ConfirmView` answers with a presigned AWS address that lets its holder see and drive the
 * browser. It is handed to the DCV client (`view/liveView.ts`) inside the confirmation's task
 * and is not kept: no signal, no store, no attribute, no message holds it, and it is never
 * drawn. The calls of this page stay off the app's error channel (`handled`): the page says
 * its own failures, where the reader is looking.
 *
 * ── Order, in the confirmation ──
 *
 * The DCV client is loaded BEFORE the link is redeemed. A server without it (the operator
 * installs it, `README.md`) is found out while the link is still good, and "Try again" works
 * once it is there. After the redemption nothing throws: a failure then is `lost`, because
 * the one thing "Try again" could do is redeem a spent link.
 */
export const route = defineFileRoute('/view/:ref', { info: { title: 'view.title', skeleton: 'text' } });

type Phase = 'loading' | 'ready' | 'gone' | 'connecting' | 'live' | 'ended' | 'lost' | 'over' | 'expired';

/** The id the DCV client is given to draw in. One view per page, so one id. */
const DISPLAY_ID = 'live-view-display';

/**
 * AWS's own component assumes this viewport when it is told none (`BrowserLiveView.tsx`,
 * `DEFAULT_REMOTE_WIDTH` and `DEFAULT_REMOTE_HEIGHT`); so does this page, for an answer
 * without one.
 */
const DEFAULT_VIEWPORT = { width: 1920, height: 1080 };

/** The page explains these itself, so they are not also on the app's error channel. */
const HANDLED = { handled: (_error: RpcError) => true };

/**
 * The heartbeat is the page's own doing, not the reader's: its failures are never on the app's
 * error channel, and a 401 does not take the reader away to sign in (`probe`).
 */
const BACKGROUND = { ...HANDLED, probe: true };

/** A failure for `createSubmit`, in the page's own words. */
const failure = (code: string, message: string): Error => Object.assign(new Error(message), { code });

const loadSdk = createSdkLoader(DCV_SDK_PATH);

const nextFrame = (): Promise<void> => new Promise((resolve) => requestAnimationFrame(() => resolve()));

export default function ViewPage() {
  const params = useParams<{ ref: string }>();
  const [phase, setPhase] = createSignal<Phase>('loading');
  const [info, setInfo] = createSignal<GetViewResponse | undefined>(undefined);
  const [viewport, setViewport] = createSignal(DEFAULT_VIEWPORT);
  const [painted, setPainted] = createSignal(false);
  const [scale, setScale] = createSignal(1);
  /* A view starts with the agent driving: taking over is the reader's own press. */
  const [control, setControl] = createSignal<Control>('CONTROL_AGENT');

  let view: LiveView | undefined;
  let controlHandle = '';
  let stage: HTMLDivElement | undefined;
  let resizes: ResizeObserver | undefined;
  let left = false;
  /* Why the control shown is not the one the reader chose; gone at their next press. */
  const [notice, setNotice] = createSignal<ControlNotice | undefined>(undefined);

  /** The browser ended, or the server no longer knows this page: the picture goes, the page says which. */
  const finish = (to: 'over' | 'expired'): void => {
    heartbeat.stop();
    view?.close();
    view = undefined;
    setNotice(undefined);
    setPhase(to);
  };

  const heartbeat = createHeartbeat({
    send: () => viewerClient.heartbeat({ controlHandle }, BACKGROUND),
    isHidden: () => document.hidden,
    onAnswer: (answer, lapsed) => {
      /* The reader's own press is being answered: that answer is the newer one. */
      if (left || change.busy()) return;
      const outcome = afterBeat(control(), answer, lapsed);
      if (outcome.kind === 'over') return void finish('over');
      if (outcome.kind === 'same') return;
      setControl(outcome.control);
      setNotice(outcome.notice);
    },
    onError: (error) => {
      if (left) return;
      /* The handle is unknown or the session is over: no later beat can succeed. */
      const unknown = errorReason(error, 'viewer.v1') === 'VIEW_NOT_FOUND';
      if (unknown || (error instanceof RpcError && error.code === 'unauthenticated')) finish('expired');
    },
  });

  const onVisibility = (): void => heartbeat.visibilityChanged();
  /* A page that is being left stops at once; one restored from the back/forward cache resumes. */
  const onPageHide = (): void => heartbeat.stop();
  const onPageShow = (): void => {
    if (beating()) heartbeat.start();
  };
  /* On mount: the component's body also runs where there is no document. */
  onSettled(() => {
    document.addEventListener('visibilitychange', onVisibility);
    window.addEventListener('pagehide', onPageHide);
    window.addEventListener('pageshow', onPageShow);
  });

  onCleanup(() => {
    left = true;
    heartbeat.stop();
    document.removeEventListener('visibilitychange', onVisibility);
    window.removeEventListener('pagehide', onPageHide);
    window.removeEventListener('pageshow', onPageShow);
    view?.close();
    view = undefined;
    resizes?.disconnect();
  });

  /** What the link is for. Rejects when the call failed, for `createSubmit`. */
  const load = createSubmit(async () => {
    const ref = params.ref;
    try {
      const answer = await viewerClient.getView({ ref }, HANDLED);
      if (left || params.ref !== ref) return;
      setInfo(answer);
      setPhase('ready');
    } catch (error: unknown) {
      if (left || params.ref !== ref) return;
      if (errorReason(error, 'viewer.v1') === 'VIEW_NOT_FOUND') return void setPhase('gone');
      throw error;
    }
  });

  createEffect(
    () => params.ref,
    () => load.run(),
  );

  const confirm = createSubmit(async () => {
    let sdk: DcvSdk;
    try {
      sdk = await loadSdk();
    } catch {
      /* Offline, the import fails as it does on a server without the SDK; that is not the
         operator's doing, and `Failed` says the connection is the problem. */
      if (navigator.onLine === false) throw failure('unavailable', 'offline');
      throw failure('failed_precondition', t('view.sdkMissing'));
    }

    let answer;
    try {
      answer = await viewerClient.confirmView({ ref: params.ref }, HANDLED);
    } catch (error: unknown) {
      if (errorReason(error, 'viewer.v1') === 'VIEW_NOT_FOUND') return void setPhase('gone');
      throw error;
    }

    /* The link is spent from here on. Nothing below rejects: see the note above. */
    if (left) return;
    const size = {
      width: answer.viewportWidth > 0 ? answer.viewportWidth : DEFAULT_VIEWPORT.width,
      height: answer.viewportHeight > 0 ? answer.viewportHeight : DEFAULT_VIEWPORT.height,
    };
    controlHandle = answer.controlHandle;
    setViewport(size);
    setPainted(false);
    setPhase('connecting');
    /* The stage is in the document, at its size, before the client is pointed at it. */
    await nextFrame();
    fit();

    try {
      const opened = await openLiveView(sdk, {
        url: answer.liveViewUrl,
        divId: DISPLAY_ID,
        sdkPath: DCV_SDK_PATH,
        width: size.width,
        height: size.height,
        onFirstFrame: () => setPainted(true),
        onEnded: () => {
          view = undefined;
          setPhase('ended');
        },
      });
      if (left) return void opened.close();
      view = opened;
      setPhase('live');
    } catch {
      setPhase('lost');
    }
  });

  /** "Take control" and "Return control to agent": the control shown is the one the server confirmed. */
  const change = createSubmit(async (to: 'CONTROL_AGENT' | 'CONTROL_HUMAN') => {
    const answer = await viewerClient.setControl({ controlHandle, control: to }, HANDLED);
    if (answer.control === 'CONTROL_UNSPECIFIED') throw failure('unknown', t('view.controlUnknown'));
    setControl(answer.control);
    setNotice(undefined);
    /* A beat sent before this answer may still say the old control: drop it, ask again. */
    heartbeat.restart();
  });

  const driving = () => control() === 'CONTROL_HUMAN';
  const streaming = () => phase() === 'connecting' || phase() === 'live';
  /* As long as the picture is on screen, and after it while the reader still holds the browser. */
  const beating = () => streaming() || (phase() === 'ended' && driving());

  createEffect(beating, (on) => {
    if (on) heartbeat.start();
    else heartbeat.stop();
  });

  /** The picture is the remote viewport, scaled to the stage's width. */
  const fit = (): void => {
    if (stage) setScale(scaleFor(stage.clientWidth, viewport().width));
  };
  const mountStage = (el: HTMLDivElement): void => {
    stage = el;
    resizes?.disconnect();
    resizes = new ResizeObserver(fit);
    resizes.observe(el);
    fit();
  };

  const expires = () => {
    const value = info()?.expireTime;
    const date = value ? new Date(value) : undefined;
    if (!date || Number.isNaN(date.getTime())) return '—';
    const tag = LOCALES.find((l) => l.code === locale())?.tag ?? 'en-US';
    return new Intl.DateTimeFormat(tag, { dateStyle: 'medium', timeStyle: 'medium' }).format(date);
  };

  return (
    <div class="flex flex-col gap-4 pb-6">
      <section class="squircle surface-card rounded-card p-5 md:p-6">
        <h1 class="text-lg font-semibold">{t('view.title')}</h1>

        <Switch>
          <Match when={phase() === 'loading'}>
            <Show
              when={load.error()}
              fallback={
                /* The card's lines, before what the link is for has answered. */
                <div aria-hidden="true">
                  <div class="mt-2 h-5 w-full max-w-md rounded-full bg-fill-2" />
                  <div class="mt-5 h-10 w-full max-w-lg rounded-2xl bg-fill-2" />
                  <div class="mt-5 h-11 w-36 rounded-full bg-fill-2" />
                </div>
              }
            >
              <div class="mt-4">
                <Failed error={load.error()} onRetry={load.retry} />
              </div>
            </Show>
          </Match>

          <Match when={phase() === 'ready'}>
            <p class="mt-1 text-sm text-ink-2">{t('view.intro')}</p>
            <dl class="mt-4 grid gap-3 sm:grid-cols-3">
              <div>
                <dt class="text-xs font-semibold text-ink-3">{t('view.browser')}</dt>
                <dd class="mt-0.5 font-semibold break-words">{info()?.browserName || '—'}</dd>
              </div>
              <div>
                <dt class="text-xs font-semibold text-ink-3">{t('view.environment')}</dt>
                <dd class="mt-0.5 font-semibold break-words">{info()?.environment || '—'}</dd>
              </div>
              <div>
                <dt class="text-xs font-semibold text-ink-3">{t('view.expires')}</dt>
                <dd class="mt-0.5 font-semibold">{expires()}</dd>
              </div>
            </dl>
            <div class="mt-5 flex flex-col items-start gap-3">
              <Failed error={confirm.error()} onRetry={confirm.retry} />
              <Button loading={confirm.busy()} onClick={confirm.run}>
                {t('view.confirm')}
              </Button>
              <p class="text-xs text-ink-3">{t('view.confirmHint')}</p>
            </div>
          </Match>

          <Match when={phase() === 'gone'}>
            <Ended title={t('view.goneTitle')} hint={t('view.goneHint')} />
          </Match>
          <Match when={phase() === 'ended'}>
            <Ended title={t('view.endedTitle')} hint={t('view.endedHint')} />
          </Match>
          <Match when={phase() === 'lost'}>
            <Ended title={t('view.lostTitle')} hint={t('view.lostHint')} />
          </Match>
          <Match when={phase() === 'over'}>
            <Ended title={t('view.overTitle')} hint={t('view.overHint')} />
          </Match>
          <Match when={phase() === 'expired'}>
            <Ended title={t('view.expiredTitle')} hint={t('view.expiredHint')} />
          </Match>

          <Match when={streaming()}>
            <p class="mt-1 text-sm font-semibold break-words">{info()?.browserName}</p>
          </Match>
        </Switch>

        {/* Who drives, and the one button that changes it. It stays after the stream has
            ended while the reader still holds the browser: the agent is paused until it is
            handed back, and this is the only place that can do it. */}
        <Show when={streaming() || (phase() === 'ended' && driving())}>
          <div class="mt-4 flex flex-col items-start gap-3">
            <div role="status">
              <Show when={notice()}>
                {(why) => (
                  <p class="text-sm font-semibold">
                    {why() === 'inactive' ? t('view.returnedInactive') : t('view.returned')}
                  </p>
                )}
              </Show>
              <p class="text-sm text-ink-2">{driving() ? t('view.driving') : t('view.watching')}</p>
            </div>
            <Failed error={change.error()} onRetry={change.retry} />
            <Button
              loading={change.busy()}
              onClick={() => change.run(driving() ? 'CONTROL_AGENT' : 'CONTROL_HUMAN')}
              faceClass={
                driving()
                  ? 'h-11 rounded-full bg-fill-2 px-5 text-sm font-semibold text-ink'
                  : 'h-11 rounded-full bg-ink px-5 text-sm font-semibold text-surface'
              }
            >
              {driving() ? t('view.giveBack') : t('view.take')}
            </Button>
          </div>
        </Show>
      </section>

      <Show when={streaming()}>
        {/* The stage: a box with the remote viewport's proportions. The DCV client draws the
            viewport at its real size in the inner element, which is scaled to the box's width.
            While the agent drives, the picture takes no pointer and no keys (`inert`), so a
            stray click or keystroke does not land in the agent's page. That is a courtesy of
            this page, not a control: UNVERIFIED (architecture §12 item 6) whether AWS can make
            the stream itself view-only. */}
        <div
          ref={mountStage}
          role="region"
          aria-label={t('view.stage')}
          aria-busy={painted() ? undefined : 'true'}
          class="squircle surface-card relative w-full overflow-hidden rounded-card"
          style={{ 'aspect-ratio': `${viewport().width} / ${viewport().height}` }}
        >
          <div
            id={DISPLAY_ID}
            inert={!driving()}
            class={cn('absolute top-0 left-0 origin-top-left', !driving() && 'pointer-events-none')}
            style={{
              width: `${viewport().width}px`,
              height: `${viewport().height}px`,
              /* The CSS `scale` property, about the element's top left corner. */
              scale: String(scale()),
            }}
          />
          <Show when={!painted()}>
            <p class="absolute inset-0 grid place-items-center text-sm text-ink-3" role="status">
              {t('view.connecting')}
            </p>
          </Show>
        </div>
      </Show>
    </div>
  );
}

/** A state the page cannot leave by itself: what happened, what to do, and the way home. */
function Ended(props: { title: string; hint: string }) {
  return (
    <div class="mt-4 flex flex-col items-start gap-4" role="alert">
      <div>
        <p class="font-semibold">{props.title}</p>
        <p class="mt-1 text-sm text-ink-2">{props.hint}</p>
      </div>
      <a
        href={paths()}
        class="press inline-flex h-11 shrink-0 items-center justify-center rounded-full bg-fill-2 px-5 text-sm font-semibold text-ink"
      >
        {t('notFound.home')}
      </a>
    </div>
  );
}
