/**
 * The AWS DCV Web Client SDK, as far as this page uses it: load it, authenticate with the
 * presigned Live View address, connect, and scale the remote display into the page.
 *
 * AgentCore's Live View is an AWS DCV stream, and a browser connects to it with the DCV Web
 * Client SDK. How the presigned address is used is taken from AWS's own component, since the
 * Developer Guide page (`reference/sources/aws-agentcore-devguide/browser-dcv-integration.md`)
 * only shows that component's props:
 *
 *   - `BrowserLiveView.tsx` in https://github.com/aws/bedrock-agentcore-sdk-typescript
 *     (`src/tools/browser/live-view/`): `dcv.authenticate(signedUrl, …)`, with the address's own
 *     query (the SigV4 signature) returned from the `httpExtraSearchParams` callback, then a
 *     connection with the session id and token of the `success` callback, the same callback,
 *     and a display locked to the session's viewport;
 *   - the SDK reference, https://docs.aws.amazon.com/dcv/latest/websdkguide/dcv-module.html:
 *     `authenticate(url, callbacks)`, `connect(config)` and its `ConnectionConfig`.
 *
 * AWS's component is React and bundles the SDK; this app is neither React nor allowed to
 * redistribute the SDK, so it calls `dcv.connect` itself and loads `dcv.js` at run time from a
 * path the operator serves (`config.ts`, `DCV_SDK_PATH`).
 *
 * Run against a real AgentCore browser session on 2026-12-16 (SDK 1.15.5, Chromium): the
 * address is accepted, the stream connects and paints. UNVERIFIED (architecture §12 item 6):
 * what happens to a connected stream when the presigned address expires, and whether the
 * stream can be made view-only on the server; see `../../README.md`.
 *
 * ── The address ──
 *
 * The presigned address is a bearer capability. In this module it lives in the arguments of
 * `openLiveView` and in one closure the SDK calls back, and is dropped when the view closes.
 * It is never put into an `Error` (a caller may log one), never into the DOM, and the SDK's own
 * logging is switched off, since the SDK logs the addresses it connects to.
 */

/** What this page calls on a DCV connection. */
export interface DcvConnection {
  disconnect(): void;
  requestDisplayLayout?(layout: readonly DcvDisplay[]): unknown;
}

interface DcvDisplay {
  name: string;
  rect: { x: number; y: number; width: number; height: number };
  primary: boolean;
}

type ExtraSearchParams = () => URLSearchParams;

interface DcvAuthCallbacks {
  promptCredentials: () => void;
  error: (authentication: unknown, error: unknown) => void;
  success: (authentication: unknown, sessions: ReadonlyArray<{ sessionId?: string; authToken?: string }>) => void;
  httpExtraSearchParams: ExtraSearchParams;
}

interface DcvConnectionConfig {
  url: string;
  sessionId: string;
  authToken: string;
  /** The id of the element the SDK creates its canvas in. */
  divId: string;
  /** Where the SDK loads its workers from: the directory `dcv.js` is in. */
  baseUrl: string;
  observers: {
    httpExtraSearchParams: ExtraSearchParams;
    firstFrame: () => void;
    disconnect: (reason: unknown) => void;
  };
}

/** The part of the `dcv` module this page uses. */
export interface DcvSdk {
  authenticate(url: string, callbacks: DcvAuthCallbacks): unknown;
  connect(config: DcvConnectionConfig): Promise<DcvConnection>;
  setLogHandler?(handler: (...args: unknown[]) => void): void;
}

/**
 * A failure of this module, in words that are safe to show and to log: a code, never anything
 * the SDK said (its messages can quote the address).
 *
 *   - `sdk_missing`: `dcv.js` is not served where the deployment says it is;
 *   - `rejected`: AWS did not accept the address (expired, already used, the session ended);
 *   - `failed`: the connection could not be made.
 */
export class LiveViewError extends Error {
  readonly code: 'sdk_missing' | 'rejected' | 'failed';
  constructor(code: LiveViewError['code']) {
    super(`live view: ${code}`);
    this.name = 'LiveViewError';
    this.code = code;
  }
}

const isSdk = (value: unknown): value is DcvSdk =>
  typeof value === 'object' &&
  value !== null &&
  typeof (value as DcvSdk).authenticate === 'function' &&
  typeof (value as DcvSdk).connect === 'function';

/**
 * `sdkPath` as an absolute address, for the SDK's `baseUrl`. The SDK builds the addresses of
 * its decoder workers by joining `baseUrl` to the PAGE's address unless it is absolute: with
 * `/dcv` on `/view/<ref>` it asked for `/view/<ref>/dcv/dcv/lz4decoder-worker.js`, which is the
 * app's own document, and the worker failed (seen against a real session, SDK 1.15.5). `page`
 * is the page's address; without one (no document) the path is returned as it is.
 */
export function sdkBaseUrl(sdkPath: string, page: string | undefined = globalThis.location?.href): string {
  const path = sdkPath.replace(/\/$/, '');
  if (!page) return path;
  try {
    return new URL(path, page).href.replace(/\/$/, '');
  } catch {
    return path;
  }
}

/** The address of the SDK's entry module under `sdkPath`. */
export const sdkModuleUrl = (sdkPath: string): string => `${sdkPath.replace(/\/$/, '')}/dcv.js`;

/**
 * Loads the SDK's ES module build from `sdkPath`, the first time; the module is kept after.
 * Rejects with `sdk_missing` when nothing usable is there: the file server answers an unknown
 * path with the app's own document, which is not a module, and so does a deployment that never
 * installed the SDK. `load` is the dynamic import, replaceable in a test.
 */
export function createSdkLoader(
  sdkPath: string,
  load: (url: string) => Promise<unknown> = (url) => import(/* @vite-ignore */ url),
): () => Promise<DcvSdk> {
  let loaded: Promise<DcvSdk> | undefined;
  return () => {
    loaded ??= load(sdkModuleUrl(sdkPath)).then(
      (module) => {
        /* The ESM build's default export is the `dcv` object; a build that exports its
           members by name is taken as it is. */
        const sdk = (module as { default?: unknown } | null)?.default ?? module;
        if (!isSdk(sdk)) throw new LiveViewError('sdk_missing');
        return sdk;
      },
      () => {
        throw new LiveViewError('sdk_missing');
      },
    );
    /* A failed load is asked for again by the next press: the operator may have fixed it. */
    loaded.catch(() => {
      loaded = undefined;
    });
    return loaded;
  };
}

/**
 * The factor that fits a remote display `remoteWidth` wide into a box `boxWidth` wide. The box
 * has the display's own proportions (the page gives it that `aspect-ratio`), so one factor
 * fits both ways. Never 0 or negative: a box not laid out yet scales to 1.
 */
export function scaleFor(boxWidth: number, remoteWidth: number): number {
  if (!(boxWidth > 0) || !(remoteWidth > 0)) return 1;
  return boxWidth / remoteWidth;
}

export interface LiveViewOptions {
  /** The presigned Live View address. */
  url: string;
  /** The id of the element the stream is drawn in, sized `width` by `height` CSS pixels. */
  divId: string;
  /** The directory the SDK was loaded from (`DCV_SDK_PATH`). */
  sdkPath: string;
  /** The remote browser's viewport, which the display must match. */
  width: number;
  height: number;
  /** The first frame is on screen. */
  onFirstFrame: () => void;
  /** The stream ended after it had connected: closed by the server, the network or the session. */
  onEnded: () => void;
}

export interface LiveView {
  /** Disconnects and forgets the address. Safe to call twice. */
  close(): void;
}

/**
 * Authenticates with the presigned address and connects. Resolves once the connection is made
 * (the first frame follows, `onFirstFrame`); rejects with a `LiveViewError`.
 */
export function openLiveView(sdk: DcvSdk, options: LiveViewOptions): Promise<LiveView> {
  let query: URLSearchParams | undefined;
  try {
    query = new URL(options.url).searchParams;
  } catch {
    /* The parser's own error quotes what it was given. */
    return Promise.reject(new LiveViewError('failed'));
  }

  /* The SDK appends these to every request it makes for this session: the signature is how
     the stream is authorized. A copy each time, so the SDK cannot alter the original. */
  const extra: ExtraSearchParams = () => new URLSearchParams(query);
  let connection: DcvConnection | undefined;
  let closed = false;
  let connected = false;
  /* The address was accepted. The SDK then closes its authentication socket, and reports
     that close through the `error` callback ("Failed to communicate with server") although
     `success` has already been called: seen against a real session with SDK 1.15.5. After
     `success`, the authentication callbacks therefore say nothing more; a failure from then
     on is the connection's, which rejects or disconnects by itself. */
  let accepted = false;

  const close = (): void => {
    if (closed) return;
    closed = true;
    query = undefined;
    try {
      connection?.disconnect();
    } catch {
      /* Already gone. */
    }
    connection = undefined;
  };

  /* The SDK logs the URLs it opens to the console. A handler that drops every entry keeps
     the address out of it. */
  try {
    sdk.setLogHandler?.(() => undefined);
  } catch {
    /* An SDK without the hook: nothing to switch off. */
  }

  return new Promise<LiveView>((resolve, reject) => {
    const fail = (code: LiveViewError['code']): void => {
      close();
      reject(new LiveViewError(code));
    };

    const connect = (sessionId: string, authToken: string): void => {
      sdk
        .connect({
          url: options.url,
          sessionId,
          authToken,
          divId: options.divId,
          baseUrl: sdkBaseUrl(options.sdkPath),
          observers: {
            httpExtraSearchParams: extra,
            firstFrame: () => {
              if (!closed) options.onFirstFrame();
            },
            disconnect: () => {
              /* Before the connection was made this is a failure, said by the rejection. */
              if (closed || !connected) return;
              close();
              options.onEnded();
            },
          },
        })
        .then(
          (made) => {
            if (closed) {
              try {
                made.disconnect();
              } catch {
                /* Already gone. */
              }
              return;
            }
            connection = made;
            connected = true;
            /* The remote display stays the session's viewport, whatever the size of the
               page: the page scales the picture instead (`scaleFor`). */
            try {
              made.requestDisplayLayout?.([
                {
                  name: 'Main Display',
                  rect: { x: 0, y: 0, width: options.width, height: options.height },
                  primary: true,
                },
              ]);
            } catch {
              /* Not available on this connection: the display keeps the size it has. */
            }
            resolve({ close });
          },
          () => fail('failed'),
        );
    };

    try {
      sdk.authenticate(options.url, {
        /* A presigned address needs no credentials; being asked for some means it was not
           accepted. */
        promptCredentials: () => {
          if (!accepted) fail('rejected');
        },
        error: () => {
          if (!accepted) fail('rejected');
        },
        success: (_authentication, sessions) => {
          if (accepted || closed) return;
          const session = sessions[0];
          if (!session?.sessionId || !session.authToken) return fail('rejected');
          accepted = true;
          connect(session.sessionId, session.authToken);
        },
        httpExtraSearchParams: extra,
      });
    } catch {
      fail('failed');
    }
  });
}
