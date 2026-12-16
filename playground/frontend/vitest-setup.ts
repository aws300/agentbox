/**
 * The three browser objects the auth and RPC tests touch, for a test run in plain Node.
 *
 * `auth/` and `api/` read `localStorage` (the credentials), `sessionStorage` (the pending
 * sign-in) and `window.location` (which page a 401 arrived on, where to send the browser).
 * That is all of the DOM they use, so it is stood in for here in forty lines rather than by a
 * DOM implementation among the dependencies. No component is rendered by a test in this app.
 */

export {};

class MemoryStorage implements Storage {
  #items = new Map<string, string>();
  get length(): number {
    return this.#items.size;
  }
  clear(): void {
    this.#items.clear();
  }
  getItem(key: string): string | null {
    return this.#items.get(key) ?? null;
  }
  key(index: number): string | null {
    return [...this.#items.keys()][index] ?? null;
  }
  removeItem(key: string): void {
    this.#items.delete(key);
  }
  setItem(key: string, value: string): void {
    this.#items.set(key, String(value));
  }
  [name: string]: unknown;
}

/**
 * `location`, as far as the code under test reads it. `href` may be assigned, and `replace` is
 * recorded the same way, as the redirect it stands for: a test reads `href` to see where the
 * browser was sent. Neither moves `pathname`, as a real one would only once the page unloads.
 */
const location = {
  origin: 'http://localhost:3000',
  pathname: '/',
  search: '',
  hash: '',
  href: 'http://localhost:3000/',
  replace(url: string): void {
    location.href = new URL(url, location.origin).href;
  },
};

const history = {
  replaceState(_state: unknown, _unused: string, url: string): void {
    const next = new URL(url, location.origin);
    location.pathname = next.pathname;
    location.search = next.search;
    location.hash = next.hash;
    location.href = next.href;
  },
};

const define = (name: string, value: unknown): void => {
  Object.defineProperty(globalThis, name, { value, configurable: true, writable: true });
};

define('localStorage', new MemoryStorage());
define('sessionStorage', new MemoryStorage());
define('window', { location, history });
