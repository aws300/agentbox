import { describe, expect, it } from 'vitest';
import { desktopAddress } from './desktop';

describe('desktopAddress', () => {
  it('lets through an absolute https address and nothing else', () => {
    const page = 'https://8081-b-1.boxes.example.com/vnc.html?ticket=t&autoconnect=true&resize=scale&view_only=true';
    expect(desktopAddress(page)).toBe(page);
    expect(desktopAddress('http://8081-b-1.boxes.example.com/vnc.html')).toBe('');
    expect(desktopAddress('javascript:alert(1)')).toBe('');
    expect(desktopAddress('/vnc.html')).toBe('');
    expect(desktopAddress('')).toBe('');
  });
});
