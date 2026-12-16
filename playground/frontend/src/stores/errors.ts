import { createRoot, createSignal } from 'solid-js';
import { describeError, type ApiError } from '@/api/errors';

/**
 * The app-wide error channel: every backend or sign-in failure lands here once, as the
 * backend's `error` (+ numeric code) and `error_description` (+ the IdP's own error, when the
 * backend wrapped one).
 *
 * It holds the LAST error and nothing else. There is no toast layer in this app: the page
 * renders `last()` where the reader is already looking (`routes/index.tsx` puts it in the
 * card), and it stays until something clears it, because it is the explanation of why the page
 * is empty and not a confirmation that may leave after four seconds.
 */
function createErrorStore() {
  const [last, setLast] = createSignal<ApiError | null>(null);

  /** Publishes an error: anything thrown, or an already-described `ApiError`. */
  const report = (err: unknown): ApiError => {
    const described = isApiError(err) ? err : describeError(err);
    setLast(described);
    return described;
  };

  const clear = (): void => void setLast(null);

  return { last, report, clear };
}

function isApiError(value: unknown): value is ApiError {
  return (
    typeof value === 'object' &&
    value !== null &&
    !(value instanceof Error) &&
    typeof (value as ApiError).error === 'string' &&
    typeof (value as ApiError).error_description === 'string'
  );
}

export const errorStore = createRoot(createErrorStore);
export const reportError = (err: unknown): ApiError => errorStore.report(err);
