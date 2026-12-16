import { describe, expect, it } from 'vitest';
import { FIT_JS, launchScript } from './launch';

const fit = new Function(`return ${FIT_JS}`)() as (pattern: string, path: string) => number;

/** Run the in-page script against an address; what it names on the root, or `undefined`. */
const named = (routes: [string, string][], pathname: string, base = ''): string | undefined => {
  let value: string | undefined;
  const document = { documentElement: { setAttribute: (_name: string, v: string) => void (value = v) } };
  new Function('location', 'document', launchScript(routes, base))({ pathname }, document);
  return value;
};

describe('the launch', () => {
  it('fits a pattern to an address', () => {
    expect(fit('/', '/')).toBe(0);
    expect(fit('/', '/about')).toBe(-1);
    expect(fit('/about', '/about')).toBe(3);
    expect(fit('/about', '/about/')).toBe(3);
    expect(fit('/users/:id', '/users/7')).toBe(5);
    expect(fit('/users/:id', '/users')).toBe(-1);
    expect(fit('/users/:id?', '/users')).toBe(3);
    expect(fit('/users/:id', '/users/7/edit')).toBe(-1);
    expect(fit('/*rest', '/anything/at/all')).toBe(-0.5);
  });

  it('names the skeleton of the closest route', () => {
    const routes: [string, string][] = [
      ['/', ''],
      ['/users', 'rows'],
      ['/users/new', 'text'],
      ['/users/:id', 'cards'],
      ['/*404', 'text'],
    ];
    expect(named(routes, '/')).toBeUndefined();
    expect(named(routes, '/users')).toBe('rows');
    expect(named(routes, '/users/new')).toBe('text');
    expect(named(routes, '/users/7')).toBe('cards');
    expect(named(routes, '/nowhere')).toBe('text');
  });

  it('reads the address under a base', () => {
    expect(named([['/', ''], ['/users', 'rows']], '/repo/users', '/repo')).toBe('rows');
    expect(named([['/', 'cards']], '/repo', '/repo')).toBe('cards');
  });

  it('a page with no skeleton wins over a catch-all with one', () => {
    expect(named([['/plain', ''], ['/*rest', 'rows']], '/plain')).toBeUndefined();
  });
});
