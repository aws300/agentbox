import { createSignal, type Accessor } from 'solid-js';

/**
 * The least time a submit is busy before its FAILURE is shown, in ms. A request that cannot
 * leave the device fails in a millisecond, and a spinner gone before it is seen reads as a press
 * that did nothing. A success is never held.
 */
export const FAILURE_AFTER_MS = 600;

/**
 * A submit's failure. `code` is `unavailable` when no server answered (the device is offline,
 * the connection dropped), else the rejection's own `code`, else `unknown`.
 */
export interface SubmitError {
  code: string;
  message: string;
}

export interface Submit<A extends unknown[]> {
  /** True from the moment `run` is called until the task settles. */
  busy: Accessor<boolean>;
  /** The last run's failure, or `undefined`: cleared when it runs again and by `dismiss`. */
  error: Accessor<SubmitError | undefined>;
  /** Fire the task. Returns nothing, so it goes straight into `onClick`. */
  run: (...args: A) => void;
  /** Run the task again with the arguments of the last `run`: what "Try again" calls. */
  retry: () => void;
  /** Forget the failure without asking again. */
  dismiss: () => void;
}

/**
 * Any rejection as a `SubmitError`. `fetch` and a dynamic import both reject with a `TypeError`
 * when no server answered, so that, and a device that says it is offline, is `unavailable`.
 */
export const failureOf = (err: unknown): SubmitError => {
  const code = (err as { code?: unknown } | null)?.code;
  return {
    code: typeof code === 'string' ? code : err instanceof TypeError || navigator.onLine === false ? 'unavailable' : 'unknown',
    message: err instanceof Error ? err.message : String(err),
  };
};

/**
 * createSubmit: the states of a control that sends a request (a save, a confirm, a sign-in).
 *
 *     const save = createSubmit(async () => {
 *       await api.save(draft());      // the request
 *       close();                      // what the press was for, after the answer
 *     });
 *
 *     <Failed submit={save} />
 *     <Button loading={save.busy()} onClick={save.run}>Save</Button>
 *
 * What it holds (`docs/principles.md`, 1.3, 5.1, 5.2 and 9):
 *
 *   - `busy()` from the press, so the control answers before the network does;
 *   - re-entry blocked, so a double press or a second Enter sends one request;
 *   - nothing done before the answer: the task's own lines after its `await` are the effects of
 *     success, so a form that fails has not been emptied or closed;
 *   - the failure as a value (`error()`), with `retry()`, for the caller to say where the reader
 *     is looking (`Failed`);
 *   - a failure shown no sooner than `FAILURE_AFTER_MS` after the press, so the busy state is
 *     seen first.
 *
 * The re-entry guard is a plain `let`: Solid batches writes to a microtask, so `busy()` read
 * right after `setBusy(true)` is still false and cannot guard.
 */
export function createSubmit<A extends unknown[]>(task: (...args: A) => void | Promise<void>): Submit<A> {
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal<SubmitError | undefined>(undefined);
  let inFlight = false;
  let last: A | undefined;

  const run = (...args: A): void => {
    if (inFlight) return;
    inFlight = true;
    last = args;
    setError(undefined);
    setBusy(true);
    const started = performance.now();
    void (async () => {
      let failure: SubmitError | undefined;
      try {
        await task(...args);
      } catch (err) {
        console.error('[submit]', err);
        failure = failureOf(err);
        const rest = FAILURE_AFTER_MS - (performance.now() - started);
        if (rest > 0) await new Promise((resolve) => setTimeout(resolve, rest));
      } finally {
        inFlight = false;
        setError(failure);
        setBusy(false);
      }
    })();
  };

  return {
    busy,
    error,
    run,
    retry: () => {
      if (last) run(...last);
    },
    dismiss: () => void setError(undefined),
  };
}
