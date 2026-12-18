import { playgroundClient } from '@/api/client';

/**
 * The address of a desktop's stream, if it may be opened: an absolute https address and nothing
 * else. It holds a one-time ticket, so it is never drawn, kept or logged.
 */
export const desktopAddress = (url: string): string => {
  try {
    return new URL(url).protocol === 'https:' ? url : '';
  } catch {
    return '';
  }
};

/**
 * Opens the desktop of the conversation's box in a new tab (`OpenDesktop`).
 *
 * The tab is opened inside the press, empty, because a tab opened after the answer is a pop-up
 * the browser blocks; it is cut off from this page (`opener = null`) before it is sent to the
 * address, and closed again when there is no address to send it to. The address is used once,
 * here, and goes nowhere else.
 */
export async function openDesktop(conversationId: string): Promise<void> {
  const tab = window.open('about:blank', '_blank');
  try {
    const answer = await playgroundClient.openDesktop({ conversationId }, { handled: () => true });
    const address = desktopAddress(answer.url);
    if (!address) throw new Error('no address for the desktop');
    if (tab) {
      tab.opener = null;
      tab.location.replace(address);
    } else {
      // The browser refused the tab: this one goes there instead of losing the ticket.
      window.location.assign(address);
    }
  } catch (error: unknown) {
    tab?.close();
    throw error;
  }
}
