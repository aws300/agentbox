# agentbox playground: frontend

The page of the playground: a signed-in user picks a scenario and chats with an agent that does
its work through agentbox. What the playground is and how it acts for the user is in
[`../README.md`](../README.md); this file is about the single-page app.

- **Log in / log out**: the OIDC authorization-code flow with PKCE through the backend's
  `auth.v1.AuthService`, and the IdP's end-session endpoint. The avatar opens a menu with the
  reader's name and e-mail, Light / Dark / Auto, Full screen, Language and Log out.
- **The page** (`/`, `src/routes/index.tsx`), on `playground.v1.PlaygroundService`:
  - **the scenario switch**: the scenarios of `ListScenarios`, each a Box, as one group of
    radios drawn as compact tiles (the name and, in small text, the AgentCore component behind
    it), so seven stay in view on a phone and on a desktop; under the tiles, the chosen
    scenario's description and its starter prompts as buttons that send the prompt;
  - **the conversation**: the reader's messages, the agent's text as it streams (`Chat`, a
    server stream), read as Markdown (below), compact tool-call rows that open to the call's summary and the start of its
    answer, "Stop the agent", "New conversation" (which can be taken back);
  - **the results panel**: files the agent showed (`artifactAdded` events). Images are read
    through `GetArtifact` into a Blob and drawn in place, and open large in a dialog; other files
    are downloads. "Watch the browser live" is the view-page link of a `watchLink` event, opened
    in a new tab with no opener. Under `lg` the panel stands below the conversation;
  - **the open boxes**, in the same panel: what the conversation has open in agentbox (its box,
    its cloud browser, its conversation with a sub-agent; `boxOpened` and `boxClosed` events,
    kept true by `ListOpenBoxes`), each with its kind, name, short id, state, age and a "Close"
    button, and "Close boxes" in the conversation's heading (`CloseBoxes`). The box of a custom
    image also has "Open the desktop" (`OpenDesktop`, `src/chat/desktop.ts`): the live stream
    of its desktop in a new tab, opened inside the press and cut off from this page; the
    address holds a one-time ticket and is used once, never drawn or kept. The page closes them
    itself on "New conversation", on a switch to another scenario and before a sign-out
    (`CloseAllBoxes`); the playground's README, "Lifecycle", has the whole table.

It is a SolidJS 2 app (file-system routing, Tailwind 4, a build that compresses every class
name) with a real session, and it is held to the principles below.

## The principles

**[`docs/principles.md`](docs/principles.md) is what every page built here is held to, and so is
every project started from a copy of this repo.** Read it before adding a page. It decides almost
nothing about how a page looks; it decides how the app **treats the person using it**: Jakob
Nielsen's ten usability heuristics, cut down to 37 numbered rules (`N.x`) that can be checked on
a running page. Each heuristic says what carries it (**Here**) and the question a review asks of
a page (**Ask**). The first is the one under all the others:

> Every press is answered at once, by something already on the device. The network decides when
> the content arrives, never whether the press was seen.

| Heuristic | What it asks of a page here, in brief |
| --- | --- |
| 1 Visibility of system status | the launch paints before the bundle (1.1); a link answers in its own frame (1.2); a request's button is busy from the press (1.3); a wait is a skeleton, the old content dimmed, or the button's spinner (1.4); a page names itself in the title and an `<h1>` (1.6); nothing shifts (1.7) |
| 2 Match with the real world | a control says what it does, a verb and its object (2.1); every string from a dictionary (2.2) |
| 3 User control and freedom | Back leaves a page, not a filter (3.1); everything that opens, closes (3.2); nothing the reader made is lost (3.3); undo before confirm (3.4); the app never moves the reader (3.5) |
| 4 Consistency and standards | a link goes, a button does (4.1); one thing, one component (4.2); the system's settings obeyed (4.3) |
| 5 Error prevention | one press, one request (5.1); nothing done before the answer (5.2); a form helps before it judges (5.3) |
| 6 Recognition rather than recall | what can be done is visible (6.1); a control without text has a name (6.2); an empty place says what belongs there (6.3) |
| 7 Flexibility and efficiency | 44px targets, no sideways scroll (7.1); what was shown comes back at once (7.2); one question, one request (7.3); a load has a budget (7.4); motion never makes the reader wait (7.5) |
| 8 Minimalist design | do not interrupt (8.1) |
| 9 Recover from errors | never silent (9.1); said where the reader looks (9.2), in their words (9.3); recovery is one press (9.4); what is in hand is kept (9.5); never sooner than 600ms (9.6) |
| 10 Help and documentation | help where the question arises (10.1); the app says what it needs (10.2) |

When two pull apart: feedback beats quiet (1 over 8), the word beats the clean screen (6 over
8), undo beats asking (3 over 5), changing the control beats explaining it (2 and 6 over 10).

How this app keeps them, beyond what the shared UI kit already does (the launch, `Shell`'s page
box, `Button`, `Failed`, `Skeleton`, `createSubmit`, the account menu as a named dialog):

- "Log in" and "Log out" are `createSubmit` requests, busy until `Authorize` or `Logout` has
  answered and no longer, a failure said at the top of the page with "Try again" (1.3, 9);
- a session probe that FAILED (offline, the backend down) is never drawn as "signed out": the
  bar keeps the avatar's plate instead of a "Log in" pill, the card does not say what signing in
  shows, and the page says the failure with "Try again", which asks again (9.1, 9.4);
- the scenarios stand as one plate of the switch's height while they are read, and a failed read
  has "Try again"; an image has its box before its pixels (1.4, 1.7, 9.4);
- a turn is one `createSubmit`: "Send message" is busy from the press until the stream has
  ended, a second turn cannot be started beside it, and a failure (a refused call such as
  `TURN_IN_PROGRESS`, a turn's `error` event, a dropped connection) is said above the composer
  with "Try again", which sends the same message again (1.3, 5.1, 9);
- the message is drawn at the press, the field is emptied only when the server has accepted the
  turn, and a turn the server never accepted takes its bubble back, so what was typed is never
  lost and never in two places (3.3, 5.2); Enter sends, but not while an input method is
  choosing a candidate (`lib/keys.ts`, 5.3);
- new text scrolls into view only for a reader already at the foot of the page (3.5); a
  conversation is kept per scenario, so switching discards nothing, and "New conversation"
  offers "Restore the previous conversation" until the next message (3.4);
- a tool call's state is a word, not a colour, and the turn has one spinner, the Send button's
  (1.4, 9.2);
- every route names its title, so a tab says which page it is, in the reader's language; the
  `/auth/*` pages say what they are doing, and the 404 says the address is not there and links
  home (1.6, 9.4);
- a guest (a backend with auth disabled) gets no "Log out", since there is nothing to end (6.1).

The scripted checks and the by-hand review are "Reviewing a page" in `docs/principles.md`, and
"Checking the response" below says how to run them here.

`docs/principles.md` is the full text of the rules. A project copied from this one keeps the
file and this section: it is how the rules travel.

| | |
|---|---|
| Framework | SolidJS 2 (`solid-js`, `@solidjs/web`), `@solidjs/router` 2 + `filesystem-routing` |
| Build | Vite 8 (Rolldown, oxc, Lightning CSS), `@solidjs/vite-plugin`: a prerendered document, compressed class names |
| Language | TypeScript 7 (strict) |
| Styling | Tailwind v4, Porcelain in light and dark, nothing a class does not ask for |
| Icons | Material Symbols, cut at build time to the names the source draws (10 today) |
| Tests | Vitest 5, in Node |
| Backend API | Connect JSON over `fetch`, unary and server-streaming; no generated client |

The dependency list is short on purpose. Do not add packages.

## What is not here, and why

- **No Markdown package, and no HTML.** The agent's text is read by this app's own small reader
  (`chat/markdown.ts`, "The agent's Markdown" below). Text that came out of a model and its
  tools is not markup this page should interpret: HTML in it is drawn as its characters, and an
  image is a link, not a fetch.
- **No conversation list and no history.** A conversation lives in the page (one per scenario)
  and, on the server, in memory with a TTL; a reload starts fresh. The demo has no store.
- **No token in the page's hands beyond the session.** The page never sees the delegated token
  the agent uses, an agentbox address or a ticket: events carry names and short summaries only.
- **No new icon.** The two glyphs that would have been natural (`download`, `open_in_new`) have
  alias spellings in the font, which `scripts/font-ligatures.test.mjs` refuses; the controls
  say it in words.

The shared UI kit in `src/components/ui` is small on purpose. When a page needs another
component, add it there, written the way the class contract below asks.

## The agent's Markdown

`chat/markdown.ts` reads the agent's text into a tree and `chat/Markdown.tsx` draws the tree. No
package, and no markup made from a string: every piece of the text reaches the page as a text
node under an element the component names, so `<script>` in an answer is nine characters.

| Read | Drawn as |
|---|---|
| `#` to `######` | a heading two levels below the page's own (`role="heading"`) |
| `**strong**`, `*emphasis*` (and `_`), `` `code` `` | `<strong>`, `<em>`, `<code>` |
| fenced code (backquotes or tildes) | `<pre><code>`, scrolling sideways in its own box; a fence still open is code already |
| `-`, `*`, `+` and `1.` lists, nested, with code and paragraphs inside an item | `<ul>`, `<ol start>` |
| pipe grids with a `---` line, `:` for alignment | `<table>`, scrolling sideways in its own box |
| `[words](address)`, `<address>`, a bare address, `![words](address)` | `<a target="_blank" rel="noopener noreferrer">`. An image is never fetched |
| anything else (quotes, rules, HTML, entities, footnotes) | the text as written |

- **An address is a link only if it is absolute `http://` or `https://`**, written without
  spaces, control or unseen characters or a backslash, with no user name before the host, and at
  most 2048 characters (`linkHref`). Otherwise the source is shown as text.
- **The text is read again from the start on every piece of the stream.** A construct that is
  not finished (`**bold`, half a link, a grid's first row) is text until the rest arrives. The
  component keeps rows by their place, so what is already drawn keeps its elements and only the
  end of the answer moves.
- **The work is bounded**: one forward pass, nesting to 6 levels, a grid of at most 24 columns
  and 200 rows, a text of at most 200,000 characters. What is over a bound is drawn as text.
- Line breaks inside a paragraph are kept, as they were before there was a reader.

## Layout

```
src/
├── App.tsx, Document.tsx, router.ts   the root, the prerendered document (runtime config), the router
├── config.ts                          BACKEND_URL, ROOT_PATH, cookie mode, read from the document's metas
├── api/      rpc.ts (the unary call), stream.ts (the server-streaming call), client.ts (authClient,
│             playgroundClient), types.ts (messages and decoders), errors.ts (codes, both error
│             shapes, ErrorInfo reasons)
├── chat/     model.ts (a conversation and the pure functions that move it on: startTurn,
│             applyEvent, endTurn), Transcript, ArtifactPanel, artifacts.ts (one read per artifact),
│             boxes.ts (the open boxes and the steps of closing them, pure) and OpenBoxes.tsx,
│             markdown.ts (the agent's text to a tree, pure) and Markdown.tsx (the tree to elements)
├── auth/     credentials, pkce, profile, session, transport, flow (the coordinator), latest,
│             routes (the /auth/* paths and the return-URL check)
├── stores/   user (the bar's view of the session: load, signIn, signOut), errors (the last error),
│             i18n, theme (the mode)
├── routes/   index (the playground), auth/oidc/login, auth/oidc/callback, auth/oidc/logout, [...404]
├── components/layout/  Shell (the bar, and the page's box while a page is not there; rendered once,
│                       in App.tsx), ProfileMenu, column (SHELL_COLUMN, shared with the launch)
├── components/ui/      Avatar, Button, Failed, Icon, MenuRow, Popover, Skeleton, Spinner
├── lib/      cn and tw; launch (the first paint); createSubmit (a request's states); keys (Enter
│             and input methods); the panel
│             placement; the name's colour; title (the document title, APP_NAME)
├── styles/index.css                   Porcelain, light and dark, every material a @utility
└── locales/  en.ts, zh.ts (both bundled; zh is typed as the whole dictionary)
build/        the class contract and the sheet's text (plain JavaScript, with unit tests)
scripts/      the two gates, the icon scanner and the font cutter
docs/         principles.md: the usability baseline every page here is held to (ten heuristics, 37 rules)
```

`build/`, `scripts/`, `src/lib/`, `src/styles/index.css`, `src/stores/i18n.ts`,
`src/stores/theme.ts` and `src/components/ui/` are a self-contained UI kit, the same files in
`viewer/frontend` and `playground/frontend` (but for `lib/title.ts`'s `APP_NAME`, and
`lib/keys.ts`, which only the playground has). Keep the class contract when changing them, and
make the change in both apps; `diff -r` the two directories to audit. `Avatar.tsx` draws the photo, and
`vite.config.ts`'s header lists what in the build is this app's.

## Commands

```bash
npm ci
npm run dev                       # vite on :3000, original class names, hot reload
npx tsc --noEmit
npx vitest run
npx vite build                    # dist/client/, compressed names
node scripts/check-classes.mjs    # the class gate (reads dist/)
node scripts/check-css.mjs        # the icon font, the prefix invariants (reads dist/client/)
MANGLE=0 npx vite build           # original names: for debugging a style
```

`npm run dev` proxies RPC paths (`/<package>.v<N>.<Service>/<Method>`) to a backend on
`localhost:8080`, which is where the playground backend (`../backend`) listens; `BACKEND=http://host:port npm run dev` points it somewhere
else. With `dependencies.auth` empty in the backend's config the backend is in guest mode and
the page shows the scenarios without a sign-in (a turn then needs the backend's static agentbox
token, see `../README.md`).

## The session

`components/layout/Shell.tsx` asks the backend who is reading (`GetUserInfo`) once per page
load, after the first render, on any page but an `/auth/*` one: those run their own flow, and a
probe beside the code exchange would race it, so the first page after them asks. On an `/auth/*`
page the bar's slot is empty. `stores/user.ts` is what the bar and the page read; the failed
probe is `authStore.sessionError()`, which a 401 never sets (`docs/principles.md`, 9.1: a read
that failed is not "signed out"):

| State | The bar | The page |
|---|---|---|
| not asked yet, or being asked again | the avatar's plate, as the launch drew it | the heading and what the page is |
| the probe failed (no server answered, the backend refused): nobody knows | the plate; the failure at the top of the page, with "Try again" | the heading; nothing that says \"signed out\" |
| nobody signed in (the probe answered 401) | the "Log in" pill | the heading, and "Log in to start a conversation." |
| signed in | the avatar and its menu | the scenarios, the conversation, the results |
| guest (`sub: "guest"`: the backend has auth disabled) | the avatar, no "Log out" | the same as signed in |

- **Log in** (`auth/flow.ts`, `startAuthFlow`): a PKCE verifier and a `state` go into
  `sessionStorage`, `Authorize` returns the IdP's URL, the browser leaves. The pill is a
  `createSubmit` (`userStore.signIn`): busy from the press until `Authorize` has answered (a
  second press while the browser leaves starts nothing: the flow stays latched), and a
  failed `Authorize` is said at the top of the page with "Try again" (and taken off the error
  channel, so the card does not say it twice). The IdP returns to
  `/auth/oidc/callback`, which exchanges the code (`Token`) and goes back to where the reader
  was. Every way this can fail ends on `/` with the reason in the card.
- **A sign-in link** is `/auth/oidc/login?redirect_uri=<app path>` (`loginPath(…)` in
  `auth/routes.ts`). It asks the server whether the reader is signed in (a stored token the
  backend refuses is dropped, not trusted), goes straight to the destination if they are,
  and otherwise starts the sign-in, which comes back to the same path, query and hash. When
  the server cannot be asked at all it starts nothing (a sign-in would not fix the backend)
  and lands on `/`, which says the failure with "Try again".
  `redirect_uri` is an app path, not the OAuth redirect URI (always the callback): anything
  that is not a same-origin path, or that points back into `/auth/*`, becomes `/`
  (`safeReturnUrl`, which checks the value the way the browser parses it, so `/\evil.com` and
  `/<TAB>/evil.com` are refused too). The destination recorded in the OIDC `state` is checked
  the same way when it comes back.
- **Where the tokens live** follows `CREDENTIALS_COOKIE` (below). Empty: in `localStorage`,
  and every call carries `Authorization: Bearer …`; a token about to expire is refreshed.
  `true` or `*`: in HttpOnly cookies the backend sets, reads and refreshes, and `localStorage`
  holds only `{token_type:"Cookie",sub}`.
- **Log out** (`logout`): the local session is cleared, `Logout` returns the IdP's end-session
  URL, the IdP returns to `/auth/oidc/logout`, which lands on `/`. The avatar is busy until `Logout`
  has answered (`userStore.signOut`, a `createSubmit`); a failed `Logout` still lands on `/`,
  signed out.
- **A 401** from any call but the probe clears the session and sends the browser to
  `/auth/oidc/login` with the current URL as `redirect_uri`, once for however many calls failed
  together, and those calls never settle, so a page does not draw an error while the browser
  is leaving. That is the whole of "a protected page" here: a page whose calls need a session
  sends an anonymous visitor to sign in, and back, by making them. The probe's 401 is the
  answer "nobody", never a redirect, so a public page stays public. A 401 on an `/auth/*` page
  is left to that page.
- **Automatic sign-ins replace the history entry** (the login route's, and so the 401's), so
  the back button on the IdP's form returns to where the reader came from, not to a page that
  sends them straight back. The "Log in" pill is a click and adds an entry as usual.
- **The loop guard.** Within 60 seconds of a sign-in that completed in this tab, the login route
  does not redirect to the IdP again by itself: a session that dies that soon is a backend
  refusing the token it was just given, and the IdP, which still has a session, would answer at
  once, forever. The reader lands on `/` with `sign_in_loop` in the card; the pill is the retry.
  Logging out resets it (`pkce.ts`, `AUTO_SIGN_IN_COOLDOWN_MS`).

## Backend calls and errors

`api/rpc.ts` POSTs `${BACKEND_URL || origin}${ROOT_PATH}/<package>.<Service>/<Method>` with
`Connect-Protocol-Version: 1` and `credentials: 'include'`. Errors are parsed from either shape
the backends send, Connect `{code, message}` or common-go grpcmux
`{error, error_code, error_description}` (or camelCase), and every failure except the probe's
401 and `unimplemented` is published to `stores/errors.ts`, which holds the last one. The card
shows it: `error (code)`, then `error_description`, then the IdP's own error when the backend
wrapped one. There is no toast.

Message types in `api/types.ts` mirror `../protos/auth/v1/auth.proto` and
`../protos/playground/v1/playground.proto` by hand: a proto change must be mirrored there.

### How `playground.v1` is called

No generated code; three hand-written pieces.

1. **`api/types.ts`**: the messages in proto3 JSON (lowerCamelCase; `bytes` is base64, an
   `int64` a string) and one `decode*` per response that restores the defaults proto3 JSON
   omits. `ChatResponse`'s `oneof event` becomes a union on `type` (`decodeChatEvent`): the key
   that is set (`started`, `textDelta`, `toolStarted`, `toolFinished`, `artifactAdded`,
   `watchLink`, `error`, `done`) names the event, and a key this client does not know decodes
   to `unknown`, which the page ignores.
2. **`api/client.ts`**: one object per service, one line per RPC. `rpc` (unary) and
   `serverStream` both go through `auth/transport.ts` (bearer header or cookies, the
   single-flight 401 redirect) and take an `AbortSignal`.
3. **The caller** branches on machine-readable reasons, not on messages:
   `errorReason(err, 'playground.v1')` is `TURN_IN_PROGRESS`, `SIGN_IN_REQUIRED`,
   `SCENARIO_NOT_FOUND`, `CONVERSATION_NOT_FOUND` or `ARTIFACT_NOT_FOUND`, from the
   `google.rpc.ErrorInfo` detail of the Connect error; a turn's `error` event carries
   `AGENT_FAILED`, `AGENTBOX_UNAVAILABLE`, `DELEGATION_FAILED` or `TIMEOUT`. `chat/model.ts`
   (`failureKey`) maps each to a sentence in the dictionaries.

**How the stream is consumed** (`api/stream.ts`): one
`POST` with `Content-Type: application/connect+json` whose body is one envelope (a flag byte, a
4-byte big-endian length, the JSON message); the answer is HTTP 200 and a sequence of envelopes,
the last with flag `0x02` holding `{}` or `{"error": …}`. `serverStream` is an async generator:

```ts
const stop = new AbortController();
for await (const event of playgroundClient.chat({ scenarioId, conversationId, message }, { signal: stop.signal })) {
  conversation = applyEvent(conversation, event);
}
```

It ends when the server ends the stream or the signal aborts, and throws an `RpcError` when the
stream ends with an error or is cut before its last envelope. Aborting closes the request, which
is what cancels the turn on the server. A turn is a request with an effect, so nothing re-opens
a stream by itself: the reader presses "Try again". The call's deadline (`Connect-Timeout-Ms`)
is 30 minutes (`CHAT_TIMEOUT_MS`); the backend ends a turn sooner with a `TIMEOUT` event.
Whatever stands between the browser and the backend must not buffer the response and must
allow a response that is open for minutes.

## Runtime configuration

One image serves every environment. `Document.tsx` writes three `<meta>` tags whose values are
placeholders, the image's entrypoint (`Dockerfile`) replaces them when the pod starts from the
chart's env vars, and `config.ts` reads them:

| Meta | Env var | Set it to | Unset means |
|---|---|---|---|
| `app-backend-url` | `BACKEND_URL` | leave unset | same origin |
| `app-root-path` | `ROOT_PATH` | the sub-path, if any | served at `/` |
| `app-credentials-cookie` | `CREDENTIALS_COOKIE` | `true` | tokens in `localStorage` |

Metas, where this app used to assign `window.__CONFIG__` in the page: the document carries no
code of its own (one stylesheet link, the module script and the pre-paint file that sets the mode
and names the launch's skeleton, all three files), so it can be served under `script-src 'self'`
with no hash and no nonce, and `check-classes` fails a document that gains an inline script.
The pre-paint file is built once for every environment, so it reads the address against the
build's base and not `ROOT_PATH`: served under a sub-path, the launch names no skeleton and the
page's own `Shell` shows it a moment later, once the bundle has run. With `ROOT_PATH` set the entrypoint also prefixes the document's
`src`/`href` and the sheet's `url()`; the router takes it as its base (`router.ts`), and lazy
chunks are imported by relative path.

## Adding to it

Each of these is held to `docs/principles.md`; the rules it answers to are named.

- **A page is a file.** `src/routes/settings.tsx` is `/settings`; its default export is the
  page's content, which `Shell` (rendered once, in `App.tsx`) draws under the bar. Do not render
  `Shell` in a page. `paths.settings()` (from `src/router.ts`) is then a typed link. Its `route`
  export names the page, a dictionary key that `Shell` writes into the document's title in the
  reader's language and that the page draws as its `<h1>` (1.6), and the skeleton that pictures
  it, `text`, `rows` or `cards`, or none when none of them does (1.1, 1.2):

  ```tsx
  export const route = defineFileRoute('/settings', { info: { title: 'settings.title', skeleton: 'cards' } });
  ```

- **A button that sends a request** is a `Button` whose `loading` is a `createSubmit`'s `busy()`,
  with a `Failed` above it for the failure; what the press was for happens after the `await`, in
  the task (1.3, 5.1, 5.2, 9). Its label is a verb and its object (2.1):

  ```tsx
  const save = createSubmit(async () => {
    await thingClient.saveThing(draft());   // rejects when the call fails
    close();
  });
  <Failed error={save.error()} onRetry={save.retry} />
  <Button loading={save.busy()} onClick={save.run}>{t('thing.save')}</Button>
  ```

  An `RpcError`'s `code` is the Connect code, so a call that reached no server is `unavailable`
  and `Failed` says "Could not reach the server". Pass `handled` in the call's options for an
  error the control says itself, so it is not also on the error channel.
- **Data that is waited for** stands in a `<Loading>` whose fallback is a `Skeleton`; a list
  being refreshed stays, dimmed in place, never emptied (1.4). Two parts that ask the same
  question share one request (7.3).
- **A place to go is a link** (`<a href={paths.x()}>`), an action a `Button`, a choice the
  platform's own control (4.1). Something that opens closes by Escape and a press outside, and
  its trigger says `aria-expanded` (3.2, 6.2): `Popover` takes a `label` for that.
- **A string** goes in `src/locales/en.ts` and `zh.ts`. `zh.ts` is typed as the whole
  dictionary, so a key added to one and not the other does not compile.
- **An icon** is `<Icon name="…" />`, or an `icon` prop or field. The build re-scans the source
  and, when the set of names has changed, re-cuts the font with Python:
  `pip install fonttools brotli`, or point `PYTHON` at an interpreter that has them. Commit
  `public/assets/fonts/`, `src/generated/` and `scripts/material-symbols-glyphs.txt` afterwards.
  A build with no Python and an unchanged icon set needs none.
- **A class** goes where the contract below says. The gates say when one does not.

## The class contract

Every class name ships compressed (`flex items-center gap-3` is `a c X`), in the markup, the
script and the stylesheet alike. The build renames a class only where it can find one, and it
finds one in exactly three places:

1. a JSX attribute named `class`, or whose name ends in `Class` (`triggerClass`, `padClass`);
2. an argument of `cn(...)` (`src/lib/cn.ts`);
3. a template literal tagged `tw`.

```tsx
// Renamed
<div class="flex items-center" />
<i class={open() ? 'rotate-180' : 'text-ink-3'} />      // both branches
cn('shrink-0', props.danger && 'text-fail-ink')
const BOXES = { sm: tw`size-8`, lg: tw`size-12` };       // tw, for a class held in a record

// NOT renamed, so the element loses its style: a class in a plain string
const SIZES = { sm: 'size-8' };
```

Three rules follow, and `check-classes` fails the build output on each:

- **`cn` does not merge conflicting utilities** (there is no `tailwind-merge`: it cannot work on
  names like `a` and `b`). A component takes the caller's value INSTEAD of its default
  (`props.padClass ?? 'p-4'`), so the two never meet on one element.
- **A `<style>` in `Document.tsx` may not use a class selector.** Nothing renames a stylesheet
  held in a string.
- **Tailwind reads comments.** A utility named in a comment under `src/` becomes a rule in the
  sheet, and the gate fails a rule no markup writes. Reword the comment (`container`, `table`,
  `static` and `contents` are the ones that have happened here).

The whole account (how the names are assigned, why the sheet is renamed in a `transform`, the
custom properties, the launch and the pre-paint file, the icon font's checks) is in the header
comments of `vite.config.ts`, `build/classes.mjs`, `build/sheet.mjs` and the files in `scripts/`.

## Tests

`npx vitest run` covers the class contract and the icon scanner (`build/`, `scripts/`), the
launch's route matching, `createSubmit`, the document title, the avatar's colour, and the whole
of `auth/` and `api/`: PKCE and the callback's `state`, both token modes, refresh, the
single-flight 401, the probe, both error shapes, `ErrorInfo`, the stream's envelopes (split
across chunks, an error at the end, a cut connection, an abort), the `playground.v1` decoders,
the conversation model (`chat/model.test.ts`: every event, and the three ways a turn ends), the
open boxes (`chat/boxes.test.ts`: the list, and every state of a row and its Close button: at
rest, busy, gone with the answer, not closed, the retry), the order of a sign-out
(`stores/user.test.ts`: the boxes are closed before the session is ended) and
the Markdown reader (`chat/markdown.test.ts`: each construct, unfinished ones, addresses that
are not links, HTML and oversized input, a text read prefix by prefix). They
run in Node; `vitest-setup.ts` stands in for the storage and the location they read, and no
component is rendered by a test.

## Checking the response

The gates do not press anything. `docs/principles.md` ("Reviewing a page") names the two checks
that do. They are not scripted in this repository; do them by hand, or with a browser driver,
against a production build with a backend behind it (without one every RPC is a 502 from the
preview's proxy, and the page says so):

```bash
cd ../backend && app-server -c configs/config.yaml &                 # ../backend/README.md
npx vite build && npx vite preview --port 4173 &
```

The response check loads `/` and `/nope`, then presses every link and "Send message" with the
requests held and again offline. The targets check measures the page at 393x852.

The targets check is 7.1: no control below the bar smaller than 44px, and no sideways scroll, at a
phone's width. To see the account menu (a dialog named "Account") without an IdP, run the
backend with `dependencies.auth` empty: guest mode, the avatar and no "Log out".

The response check holds the bundle and asks whether the launch is painted, and presses every
link slow and offline. Press "Log in" offline as well (busy in the press's frame, the failure no
sooner than 600ms with "Try again"); "Try again" online really leaves for the IdP. Run it when a page, a link or a
button that sends a request is added, then ask the ten **Ask** questions of the page in each
condition `docs/principles.md` lists (network off, slow, keyboard alone, a phone's width, the
second language, the network panel open).
Stop both servers afterwards.

## Deploying

`Dockerfile` builds with `npm ci && npm run build` and serves `dist/client` with Static Web
Server: the document is never cached, `/assets/**` is immutable, and the un-hashed files under
it (`icons/`, `fonts/`) revalidate. `public/healthz` is what the gateway's health check asks
for. The container listens on port 80 and serves everything that is not a backend path: `/`,
`/auth/oidc/*` (client routes; any unknown path falls back to the document), `/assets/*`,
`/healthz`. On the shared hostname the gateway sends `/auth.v1.AuthService/*`,
`/playground.v1.PlaygroundService/*` and `/v1/*` to the backend's port 8080 and the rest here.
Set `CREDENTIALS_COOKIE=true` so the session is the backend's HttpOnly cookies; leave
`BACKEND_URL` unset.
