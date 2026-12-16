import { describe, expect, it } from 'vitest';
import { APP_NAME, documentTitle } from './title';

describe('the document title', () => {
  it('names the page, then the app', () => {
    expect(documentTitle('hello world')).toBe(`hello world · ${APP_NAME}`);
    expect(documentTitle('你好，世界')).toBe(`你好，世界 · ${APP_NAME}`);
  });

  it('is the app alone for a page that names none', () => {
    expect(documentTitle(undefined)).toBe(APP_NAME);
    expect(documentTitle('')).toBe(APP_NAME);
  });
});
