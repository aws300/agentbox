/**
 * English, the base dictionary. Two levels deep, `section.key`, as in the template, so a key
 * moves between the two apps unchanged. A string is added here and in `zh.ts`.
 *
 * Both dictionaries are bundled: for a dozen strings a fetched catalogue (the template's way for
 * every language but English) would be a request and a loading state to save a few hundred bytes.
 */
export const en = {
  page: {
    hello: 'agentbox viewer',
    intro: 'Open a view link from your agent to watch its cloud browser here.',
    signedOut: 'You are asked to sign in when you open a view link.',
  },
  view: {
    title: 'View a cloud browser',
    intro: 'Your agent asked to show you this browser. Nothing is opened until you confirm.',
    browser: 'Browser',
    environment: 'Environment',
    expires: 'Link valid until',
    confirm: 'View browser',
    confirmHint: 'The link works once. To watch again later, ask your agent for a new one.',
    goneTitle: 'This view link can no longer be used',
    goneHint: 'It has expired, was already used, or was made for another account. Ask your agent for a new link.',
    sdkMissing:
      'The live view component is not installed on this server. An administrator has to add the AWS DCV Web Client SDK; the viewer README says where.',
    connecting: 'Connecting to the browser…',
    stage: 'Live view of the browser',
    watching: 'Your agent is driving. You are watching.',
    driving:
      'You are driving. Your agent is paused until you return control, or until this page is closed or left in the background for a few minutes.',
    returnedInactive: 'Control was returned to the agent because this page was inactive.',
    returned: 'Control was returned to the agent.',
    take: 'Take control',
    giveBack: 'Return control to agent',
    controlUnknown: 'The server did not say who is driving now.',
    endedTitle: 'The live view has ended',
    endedHint: 'The connection was closed. To watch again, ask your agent for a new link.',
    overTitle: 'This browser has ended',
    overHint: 'It was stopped, or it reached its time limit. To use a browser again, ask your agent to start one.',
    expiredTitle: 'This view has expired',
    expiredHint: 'This page was inactive for too long. To watch again, ask your agent for a new link.',
    lostTitle: 'The live view could not be opened',
    lostHint: 'The link has been used, so it cannot be tried again. Ask your agent for a new link.',
  },
  auth: {
    signingIn: 'Signing you in…',
    signingOut: 'Signing you out…',
    idpRejected: 'The identity provider rejected the sign-in.',
  },
  notFound: {
    title: 'Nothing is at this address',
    description: 'The link may be out of date, or the address mistyped.',
    home: 'Go to the home page',
  },
  profile: {
    openMenu: 'Open profile menu',
    menu: 'Account',
    fullScreen: 'Full Screen',
    exitFullScreen: 'Exit Full Screen',
    language: 'Language',
    logOut: 'Log out',
    logIn: 'Log in',
  },
  failed: {
    offline: 'Could not reach the server',
    offlineHint: 'Check your connection, then try again.',
    refused: 'This did not go through',
    retry: 'Try again',
  },
  theme: {
    appearance: 'Appearance',
    light: 'Light',
    dark: 'Dark',
    auto: 'Auto',
  },
};

/** The dictionary's shape. Every other language is the whole of it. */
export type Dict = typeof en;
