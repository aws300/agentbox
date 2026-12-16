import { createSignal } from 'solid-js';
import type { Accessor } from 'solid-js';

/**
 * Compatibility boolean for imperative consumers. Reactive UI should read
 * isGuestMode() so Solid can track runtime auth-mode changes.
 */
export let guestMode = false;

const [guestModeSignal, setGuestModeSignal] = createSignal(false);

/** Tracks the signal, answers from the variable — the read-after-write rule of `latest.ts`. */
export const isGuestMode: Accessor<boolean> = () => {
  guestModeSignal();
  return guestMode;
};

export function setGuestMode(value: boolean): void {
  guestMode = value;
  setGuestModeSignal(value);
}

export let onUnauthenticated: (() => Promise<void>) | null = null;
let unauthenticatedTask: Promise<void> | null = null;

export function setUnauthenticatedHandler(handler: () => Promise<void>): void {
  onUnauthenticated = handler;
  unauthenticatedTask = null;
}

/** Runs the registered 401 handler once for all concurrent callers. */
export async function runUnauthenticatedHandler(): Promise<boolean> {
  const handler = onUnauthenticated;
  if (!handler) return false;

  const task = unauthenticatedTask ?? Promise.resolve().then(handler);
  unauthenticatedTask = task;
  try {
    await task;
    return true;
  } finally {
    if (unauthenticatedTask === task) unauthenticatedTask = null;
  }
}
