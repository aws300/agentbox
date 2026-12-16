import { describe, expect, it, vi } from 'vitest';
import {
  LiveViewError,
  createSdkLoader,
  openLiveView,
  scaleFor,
  sdkBaseUrl,
  sdkModuleUrl,
  type DcvConnection,
  type DcvSdk,
  type LiveViewOptions,
} from './liveView';

const URL_WITH_SIGNATURE = 'https://dcv.example.com/live-view?X-Amz-Signature=secret&X-Amz-Expires=60';

type Auth = Parameters<DcvSdk['authenticate']>[1];
type Config = Parameters<DcvSdk['connect']>[0];

/** A `dcv` module that records what it was given and lets the test play the server. */
function fakeSdk() {
  const state: { auth?: Auth; authUrl?: string; config?: Config; made?: DcvConnection } = {};
  let settle: { resolve: (c: DcvConnection) => void; reject: (e: unknown) => void } | undefined;
  const connection = { disconnect: vi.fn(), requestDisplayLayout: vi.fn() };
  const sdk: DcvSdk = {
    authenticate: (url, callbacks) => {
      state.authUrl = url;
      state.auth = callbacks;
      return {};
    },
    connect: (config) => {
      state.config = config;
      return new Promise<DcvConnection>((resolve, reject) => {
        settle = { resolve, reject };
      });
    },
    setLogHandler: vi.fn(),
  };
  return {
    sdk,
    state,
    connection,
    accept: () => state.auth?.success({}, [{ sessionId: 'session-1', authToken: 'token-1' }]),
    connected: () => settle?.resolve(connection),
    refuse: () => settle?.reject({ code: 4, message: `could not open ${URL_WITH_SIGNATURE}` }),
  };
}

const options = (over: Partial<LiveViewOptions> = {}): LiveViewOptions => ({
  url: URL_WITH_SIGNATURE,
  divId: 'live-view-display',
  sdkPath: '/dcv',
  width: 1280,
  height: 720,
  onFirstFrame: () => undefined,
  onEnded: () => undefined,
  ...over,
});

describe('createSdkLoader', () => {
  it('imports dcv.js from the configured directory and takes its default export', async () => {
    const { sdk } = fakeSdk();
    const load = vi.fn(async () => ({ default: sdk }));
    const loader = createSdkLoader('/dcv/', load);

    await expect(loader()).resolves.toBe(sdk);
    await loader();

    expect(load).toHaveBeenCalledTimes(1);
    expect(load).toHaveBeenCalledWith('/dcv/dcv.js');
    expect(sdkModuleUrl('https://cdn.example.com/dcv')).toBe('https://cdn.example.com/dcv/dcv.js');
  });

  it('takes a module that exports the functions by name', async () => {
    const { sdk } = fakeSdk();
    await expect(createSdkLoader('/dcv', async () => ({ ...sdk }))()).resolves.toMatchObject({
      authenticate: sdk.authenticate,
    });
  });

  it('says the SDK is missing when the import fails or is not the SDK, and asks again next time', async () => {
    const { sdk } = fakeSdk();
    const load = vi
      .fn<(url: string) => Promise<unknown>>()
      .mockRejectedValueOnce(new TypeError('Failed to fetch dynamically imported module'))
      .mockResolvedValueOnce({ default: {} })
      .mockResolvedValueOnce({ default: sdk });
    const loader = createSdkLoader('/dcv', load);

    await expect(loader()).rejects.toMatchObject({ code: 'sdk_missing' });
    await expect(loader()).rejects.toBeInstanceOf(LiveViewError);
    await expect(loader()).resolves.toBe(sdk);
    expect(load).toHaveBeenCalledTimes(3);
  });
});

describe('sdkBaseUrl', () => {
  it('is absolute, so the SDK does not join it to the page’s own address', () => {
    expect(sdkBaseUrl('/dcv', 'https://viewer.example.com/view/abc')).toBe('https://viewer.example.com/dcv');
    expect(sdkBaseUrl('/dcv/', 'https://viewer.example.com/view/abc')).toBe('https://viewer.example.com/dcv');
    expect(sdkBaseUrl('https://cdn.example.com/dcv', 'https://viewer.example.com/view/abc')).toBe('https://cdn.example.com/dcv');
  });

  it('is the path itself where there is no page', () => {
    expect(sdkBaseUrl('/dcv', undefined)).toBe('/dcv');
    expect(sdkBaseUrl('/dcv', '')).toBe('/dcv');
  });
});

describe('scaleFor', () => {
  it('fits the remote display into the box', () => {
    expect(scaleFor(640, 1280)).toBe(0.5);
    expect(scaleFor(1920, 1280)).toBe(1.5);
  });

  it('is 1 for a box that has no size yet', () => {
    expect(scaleFor(0, 1280)).toBe(1);
    expect(scaleFor(640, 0)).toBe(1);
    expect(scaleFor(Number.NaN, 1280)).toBe(1);
  });
});

describe('openLiveView', () => {
  it('authenticates with the address, connects with the session it is given, and locks the display', async () => {
    const fake = fakeSdk();
    const onFirstFrame = vi.fn();
    const opening = openLiveView(fake.sdk, options({ onFirstFrame }));

    expect(fake.state.authUrl).toBe(URL_WITH_SIGNATURE);
    /* The signature travels as extra search parameters, as AWS's own component sends it. */
    expect(fake.state.auth?.httpExtraSearchParams().get('X-Amz-Signature')).toBe('secret');

    fake.accept();
    expect(fake.state.config).toMatchObject({
      url: URL_WITH_SIGNATURE,
      sessionId: 'session-1',
      authToken: 'token-1',
      divId: 'live-view-display',
    });
    /* Absolute where there is a page; the path itself where there is none. */
    expect(fake.state.config?.baseUrl).toBe(sdkBaseUrl('/dcv'));
    expect(fake.state.config?.baseUrl).toMatch(/\/dcv$/);
    expect(fake.state.config?.observers.httpExtraSearchParams().get('X-Amz-Expires')).toBe('60');

    fake.connected();
    const view = await opening;
    expect(fake.connection.requestDisplayLayout).toHaveBeenCalledWith([
      { name: 'Main Display', rect: { x: 0, y: 0, width: 1280, height: 720 }, primary: true },
    ]);

    fake.state.config?.observers.firstFrame();
    expect(onFirstFrame).toHaveBeenCalledTimes(1);

    view.close();
    view.close();
    expect(fake.connection.disconnect).toHaveBeenCalledTimes(1);
  });

  it('keeps the view when the SDK reports the close of its authentication socket after success', async () => {
    const fake = fakeSdk();
    const onEnded = vi.fn();
    const opening = openLiveView(fake.sdk, options({ onEnded }));
    fake.accept();
    /* What SDK 1.15.5 does against a real session, right after `success`. */
    fake.state.auth?.error({}, { code: 10, message: 'Failed to communicate with server.' });
    fake.state.auth?.promptCredentials();
    fake.connected();

    const view = await opening;
    expect(fake.connection.disconnect).not.toHaveBeenCalled();
    expect(onEnded).not.toHaveBeenCalled();
    view.close();
  });

  it('switches the SDK’s logging off, which would print the address', () => {
    const fake = fakeSdk();
    void openLiveView(fake.sdk, options()).catch(() => undefined);

    expect(fake.sdk.setLogHandler).toHaveBeenCalledTimes(1);
  });

  it('reports the end of a stream that had connected, once', async () => {
    const fake = fakeSdk();
    const onEnded = vi.fn();
    const opening = openLiveView(fake.sdk, options({ onEnded }));
    fake.accept();
    fake.connected();
    await opening;

    fake.state.config?.observers.disconnect({ code: 1, message: 'bye' });
    fake.state.config?.observers.disconnect({ code: 1, message: 'bye' });

    expect(onEnded).toHaveBeenCalledTimes(1);
  });

  it.each([
    ['the address is refused', (fake: ReturnType<typeof fakeSdk>) => fake.state.auth?.error({}, { code: 9 }), 'rejected'],
    ['credentials are asked for', (fake: ReturnType<typeof fakeSdk>) => fake.state.auth?.promptCredentials(), 'rejected'],
    ['no session is returned', (fake: ReturnType<typeof fakeSdk>) => fake.state.auth?.success({}, []), 'rejected'],
    [
      'the connection fails',
      (fake: ReturnType<typeof fakeSdk>) => {
        fake.accept();
        fake.refuse();
      },
      'failed',
    ],
  ])('rejects when %s, without the address in the error', async (_name, play, code) => {
    const fake = fakeSdk();
    const onEnded = vi.fn();
    const opening = openLiveView(fake.sdk, options({ onEnded }));
    play(fake);

    const error = await opening.then(
      () => undefined,
      (caught: unknown) => caught,
    );
    expect(error).toBeInstanceOf(LiveViewError);
    expect((error as LiveViewError).code).toBe(code);
    expect(String(error) + JSON.stringify(error)).not.toContain('X-Amz-Signature');
    expect(onEnded).not.toHaveBeenCalled();
  });

  it('rejects an address that is not a URL without quoting it', async () => {
    const fake = fakeSdk();
    const error = await openLiveView(fake.sdk, options({ url: 'not a url, secret' })).catch((caught: unknown) => caught);

    expect((error as LiveViewError).code).toBe('failed');
    expect(String(error)).not.toContain('secret');
    expect(fake.state.authUrl).toBeUndefined();
  });

  it('forgets the address when the view is closed', async () => {
    const fake = fakeSdk();
    const opening = openLiveView(fake.sdk, options());
    fake.accept();
    fake.connected();
    (await opening).close();

    expect([...(fake.state.config?.observers.httpExtraSearchParams() ?? [])]).toEqual([]);
  });
});
