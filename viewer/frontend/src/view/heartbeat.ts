import type { Control, HeartbeatResponse } from '@/api/types';

/**
 * The heartbeat of the view page: how agentbox knows that a person is still at this page.
 *
 * What the reader does in the live picture goes from this browser straight to AWS; agentbox
 * sees none of it. So while the picture is on screen the page says, every `HEARTBEAT_MS`, that
 * it is open. agentbox counts that as use of the browser, and it keeps a browser the reader
 * took over with the reader only while the heartbeats arrive: after 90 seconds without one,
 * control goes back to the agent (`docs/architecture.zh.md` §6.2).
 *
 * ── A hidden tab ──
 *
 * A tab in the background with the reader "driving" is exactly the case this exists for: they
 * took control and walked away. So a page that has been hidden for `HIDDEN_GRACE_MS` stops
 * sending. The grace is there because looking something up in another tab (a one-time code, a
 * password) is part of signing in, and must not cost the reader the browser. When the page is
 * shown again it sends at once, and the answer says who drives now; the page then says what
 * happened (`afterBeat`).
 *
 * ── What it never does ──
 *
 * It sends the control handle and nothing else, to this app's own backend. The handle is not
 * written to the console, a message or the page. A beat that fails is tried again at the next
 * interval and is not reported: the reader did not ask for it, and the answer they need (who
 * drives) arrives with the next one that succeeds.
 */

/** Between two heartbeats. Three of them fit in agentbox's 90 seconds with room to spare. */
export const HEARTBEAT_MS = 25_000;

/** How long a hidden page keeps sending. */
export const HIDDEN_GRACE_MS = 120_000;

export interface HeartbeatOptions<T> {
  /** Sends one heartbeat. */
  send: () => Promise<T>;
  /**
   * An answer. `lapsed` is true when heartbeats were missed before this one (the page was
   * hidden past the grace, or a beat failed), so the server may have acted on their absence.
   */
  onAnswer: (answer: T, lapsed: boolean) => void;
  /** A beat that failed. The next one is sent all the same, unless the caller stops. */
  onError: (error: unknown) => void;
  /** `document.hidden`, read when it is needed. */
  isHidden: () => boolean;
  intervalMs?: number;
  hiddenGraceMs?: number;
}

export interface Heartbeat {
  /** Sends now and then every interval. Does nothing when it is already running. */
  start: () => void;
  /** Stops, and drops the answer of a beat in flight. */
  stop: () => void;
  /** Stops and starts: the next answer is newer than whatever the caller just learned. */
  restart: () => void;
  /** Call on `visibilitychange`. */
  visibilityChanged: () => void;
}

export function createHeartbeat<T>(options: HeartbeatOptions<T>): Heartbeat {
  const interval = options.intervalMs ?? HEARTBEAT_MS;
  const grace = options.hiddenGraceMs ?? HIDDEN_GRACE_MS;

  let running = false;
  /** Hidden past the grace: nothing is sent until the page is shown again. */
  let paused = false;
  let lapsed = false;
  let inFlight = false;
  let hiddenSince: number | undefined;
  let timer: ReturnType<typeof setTimeout> | undefined;
  /** Grows on every stop, so an answer of an earlier run is told apart and dropped. */
  let run = 0;

  const schedule = (): void => {
    clearTimeout(timer);
    timer = setTimeout(beat, interval);
  };

  function beat(): void {
    if (!running || inFlight) return;
    if (hiddenSince !== undefined && Date.now() - hiddenSince >= grace) {
      paused = true;
      lapsed = true;
      return;
    }
    const mine = run;
    inFlight = true;
    const settled = (): boolean => {
      if (mine !== run) return false;
      inFlight = false;
      if (running && !paused) schedule();
      return true;
    };
    options.send().then(
      (answer) => {
        if (!settled()) return;
        const missed = lapsed;
        lapsed = false;
        options.onAnswer(answer, missed);
      },
      (error: unknown) => {
        if (!settled()) return;
        lapsed = true;
        options.onError(error);
      },
    );
  }

  const stop = (): void => {
    running = false;
    run += 1;
    inFlight = false;
    clearTimeout(timer);
    timer = undefined;
  };

  const start = (): void => {
    if (running) return;
    running = true;
    paused = false;
    hiddenSince = options.isHidden() ? Date.now() : undefined;
    beat();
  };

  return {
    start,
    stop,
    restart: () => {
      stop();
      start();
    },
    visibilityChanged: () => {
      if (!running) return;
      if (options.isHidden()) {
        hiddenSince ??= Date.now();
        return;
      }
      hiddenSince = undefined;
      if (!paused) return;
      paused = false;
      clearTimeout(timer);
      beat();
    },
  };
}

/** Why the page shows a control the reader did not choose. */
export type ControlNotice = 'inactive' | 'returned';

/** What the page does with a heartbeat's answer. */
export type BeatOutcome =
  /** The browser no longer runs: the page says so and stops. */
  | { kind: 'over' }
  /** Nothing to change. */
  | { kind: 'same' }
  /** Someone else changed who drives. `notice` is set when the reader lost control. */
  | { kind: 'control'; control: Exclude<Control, 'CONTROL_UNSPECIFIED'>; notice?: ControlNotice };

/**
 * What a heartbeat's answer means for a page that shows `shown`.
 *
 * The page shows what the server says, never what it last asked for. When the reader was
 * driving and no longer is, the page says why: after missed heartbeats it was this page's
 * absence (`inactive`); otherwise control was returned somewhere else, in another tab
 * (`returned`).
 */
export function afterBeat(shown: Control, answer: HeartbeatResponse, lapsed: boolean): BeatOutcome {
  if (answer.ended) return { kind: 'over' };
  if (answer.control === 'CONTROL_UNSPECIFIED' || answer.control === shown) return { kind: 'same' };
  if (answer.control === 'CONTROL_AGENT') {
    return { kind: 'control', control: answer.control, notice: lapsed ? 'inactive' : 'returned' };
  }
  return { kind: 'control', control: answer.control };
}
