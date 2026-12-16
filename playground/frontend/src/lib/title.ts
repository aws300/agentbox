/** The app's name: the whole document title of a page that names none, and the end of every other. */
export const APP_NAME = 'agentbox playground';

/**
 * The document's title for a page: its name, then the app's, so a tab, a bookmark and the
 * history list each say which page it is (`docs/principles.md`, 1.6).
 *
 *     documentTitle('hello world')   // 'hello world · agentbox playground'
 *     documentTitle(undefined)       // 'agentbox playground'
 */
export const documentTitle = (page: string | undefined): string => (page ? `${page} · ${APP_NAME}` : APP_NAME);
