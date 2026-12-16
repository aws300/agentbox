# Viewer frontend

The page of the agentbox viewer: a person opens a view link, signs in, confirms, and watches a
cloud browser's Live View. [`../README.md`](../README.md) is the component's documentation (what
it is for, its security properties, configuration, the DCV SDK, deployment); this file covers the
frontend's code and its rules.

It does four things.

- **Log in** and **log out**: the OIDC authorization-code flow with PKCE, through the backend's
  `auth.v1.AuthService`. The session is two `HttpOnly` cookies; this app never holds a token.
- **The avatar**: the reader's photo, or their initials on a colour computed from their name,
  opening a menu with their name and e-mail, Light / Dark / Auto, Full screen, Language and
  Log out.
- **`/view/:ref`**, the view page: what the link is for (`GetView`), "View browser"
  (`ConfirmView`, once), the live picture drawn by the AWS DCV Web Client SDK, and "Take control" /
  "Return control to agent" (`SetControl`). While the picture is on screen the page sends a
  heartbeat every 25 seconds (`Heartbeat`, `src/view/heartbeat.ts`) and shows what it answers:
  who drives now, and whether the browser still runs.
- **`/`**: one card that says what this app is, and where a failed sign-in is explained.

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

- "Log in", "Log out", "View browser", "Take control" and "Return control to agent" are
  `createSubmit` requests: busy from the press until the answer and no longer, a failure said
  above the button with "Try again" (1.3, 5.1, 9);
- the view page names the `text` skeleton and is drawn as that card, so the launch, the wait for
  what the link is for and the confirmation card stand in the same box (1.1, 1.4, 1.7);
- a link that cannot be redeemed, a stream that ended and a stream that never opened are states
  the page says in words, each with a way home; none offers "Try again", because the link is
  spent and trying again could only fail (9.3, 9.4);
- the DCV client is loaded before the link is redeemed, so a server without it, or a reader who
  is offline, is told while the link is still good and "Try again" still works (5.2, 10.2);
- who drives the browser is shown as the server confirmed it, never as the button was pressed,
  and the picture takes no input while the agent drives (1.5, 5);
- every route names its title; the `/auth/*` pages say what they are doing, and the 404 says the
  address is not there and links home (1.6, 9.4).

The scripted checks and the by-hand review are "Reviewing a page" in `docs/principles.md`, and
"Checking the response" below says how to run them here.

`docs/principles.md` is the full text of the rules.

| | |
|---|---|
| Framework | SolidJS 2 (`solid-js`, `@solidjs/web`), `@solidjs/router` 2 + `filesystem-routing` |
| Build | Vite 8 (Rolldown, oxc, Lightning CSS), `@solidjs/vite-plugin`: a prerendered document, compressed class names |
| Language | TypeScript 7 (strict) |
| Styling | Tailwind v4, Porcelain in light and dark, nothing a class does not ask for |
| Icons | Material Symbols, cut at build time to the names the source draws (9 today) |
| Tests | Vitest 5, in Node |
| Backend API | Connect JSON over `fetch`, unary; no generated client |

The dependency list is short on purpose. Do not add packages.

| | |
|---|---|
| Framework | SolidJS 2 (`solid-js`, `@solidjs/web`), `@solidjs/router` 2 + `filesystem-routing` |
| Build | Vite 8 (Rolldown, oxc, Lightning CSS), `@solidjs/vite-plugin`: a prerendered document, compressed class names |
| Language | TypeScript 7 (strict) |
| Styling | Tailwind v4, Porcelain in light and dark, nothing a class does not ask for |
| Icons | Material Symbols, cut at build time to the names the source draws |
| Tests | Vitest 5, in Node |
| Backend API | Connect JSON over `fetch`, unary; no generated client |
| Live View | the AWS DCV Web Client SDK, loaded at run time from a path the operator serves; not a dependency |

The dependency list is short on purpose. Do not add packages.

## Layout

```
src/
├── App.tsx, Document.tsx, router.ts   the root, the prerendered document (runtime config), the router
├── config.ts                          BACKEND_URL, ROOT_PATH, DCV_SDK_PATH, read from the document's metas
├── api/      rpc.ts (the unary call), client.ts (authClient, viewerClient), types.ts (messages and
│             decoders), errors.ts (codes, both error shapes, ErrorInfo reasons)
├── auth/     credentials, pkce, profile, session, transport, flow (the coordinator), latest,
│             routes (the /auth/* paths and the return-URL check)
├── view/     liveView.ts: load the DCV SDK, authenticate with the presigned address, connect, scale
├── stores/   user (the bar's view of the session), errors (the last error), i18n, theme
├── routes/   index, view/[ref] (the view page), auth/oidc/login, auth/oidc/callback,
│             auth/oidc/logout, [...404]
├── components/layout/  Shell (the bar, and the page's box while a page is not there), ProfileMenu
├── components/ui/      Avatar, Button, Failed, Icon, MenuRow, Popover, Skeleton, Spinner
├── lib/      cn and tw; launch (the first paint); createSubmit (a request's states); title
├── styles/index.css                   Porcelain, light and dark, every material a @utility
└── locales/  en.ts, zh.ts (both bundled; zh is typed as the whole dictionary)
build/        the class contract and the sheet's text (plain JavaScript, with unit tests)
scripts/      the two gates, the icon scanner and the font cutter
docs/         principles.md: the usability baseline every page here is held to
```

`build/`, `scripts/`, `src/lib/`, `src/styles/index.css`, `src/stores/i18n.ts`,
`src/stores/theme.ts` and `src/components/ui/` are a self-contained UI kit, the same files in
`viewer/frontend` and `playground/frontend` (but for `lib/title.ts`'s `APP_NAME`, and
`lib/keys.ts`, which only the playground has). Keep the class contract when changing them, and
make the change in both apps; `diff -r` the two directories to audit.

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
`localhost:8080`; `BACKEND=http://host:port npm run dev` points it somewhere else. For a live
picture, put the contents of the DCV SDK's `dcvjs-esm` directory into `public/dcv/` (git-ignored).

## The session

`components/layout/Shell.tsx` asks the backend who is reading (`GetUserInfo`) once per page
load, after the first render, on any page but an `/auth/*` one. `stores/user.ts` is what the bar
and the pages read.

- **Where the session lives.** In two `HttpOnly`, `SameSite=Strict`, host-only cookies the
  backend sets at the code exchange, reads and refreshes. `localStorage` holds only
  `{token_type:"Cookie",sub}`, a marker that a session was started. The other mode
  (tokens in `localStorage`, sent as `Authorization: Bearer`) is still in `auth/`, with its
  tests, and is switched off in `config.ts`: the backend accepts a view call from a cookie
  session only.
- **Log in** (`auth/flow.ts`, `startAuthFlow`): a PKCE verifier and a `state` go into
  `sessionStorage`, `Authorize` returns the IdP's URL, the browser leaves. The IdP returns to
  `/auth/oidc/callback`, which exchanges the code (`Token`) and goes back to where the reader
  was. Every way this can fail ends on `/` with the reason in the card.
- **A 401** from any call but the probe clears the session and sends the browser to
  `/auth/oidc/login` with the current URL as `redirect_uri`, once for however many calls failed
  together, and those calls never settle. That is how the view page is protected: its first
  call (`GetView`) answers 401 to an anonymous visitor, who signs in and comes back to the same
  view link. The return address is reduced to a same-origin path that is not under `/auth`
  (`safeReturnUrl`).
- **Log out**: the local marker is cleared, `Logout` clears the cookies and returns the IdP's
  end-session URL, the IdP returns to `/auth/oidc/logout`, which lands on `/`.
- **The loop guard.** Within 60 seconds of a sign-in that completed in this tab, the login route
  does not redirect to the IdP again by itself; the reader lands on `/` with `sign_in_loop` in the
  card (`pkce.ts`, `AUTO_SIGN_IN_COOLDOWN_MS`).

## Backend calls and errors

`api/rpc.ts` POSTs `${origin}${ROOT_PATH}/<package>.<Service>/<Method>` with
`Connect-Protocol-Version: 1` and `credentials: 'include'`. Errors are parsed from either shape
the backend sends, Connect `{code, message, details}` or common-go grpcmux
`{error, error_code, error_description}`.

Message types in `api/types.ts` mirror `../protos/auth/v1/auth.proto` and
`../protos/viewer/v1/viewer.proto` **by hand**: a proto change must be mirrored there (proto3 JSON:
lowerCamelCase, a Timestamp is an RFC 3339 string, an enum its value name), with one `decode*` per
response that restores the defaults proto3 JSON omits. `api/client.ts` has one object per service,
one line per RPC.

The view page passes `handled` for all of its calls, so its failures are said by the page itself
and are not also on the app's error channel (`stores/errors.ts`), and it branches on the
machine-readable reason, never on a message: `errorReason(err, 'viewer.v1') === 'VIEW_NOT_FOUND'`.

## The Live View address

`ConfirmView`'s answer carries a presigned AWS address that lets its holder see and drive the
browser. In this app it exists in two places only: the local variable of the confirmation's task
(`routes/view/[ref].tsx`) and one closure of `view/liveView.ts`, which the DCV SDK calls back for
the signature and which is emptied when the view closes. It is never put into a signal, a store,
an attribute, the address bar or an `Error`, and the SDK's own logging is switched off because the
SDK logs the addresses it connects to. Keep it that way when changing either file.

## Runtime configuration

One image serves every environment. `Document.tsx` writes three `<meta>` tags whose values are
placeholders, the image's entrypoint (`Dockerfile`) replaces them when the container starts from
its environment, and `config.ts` reads them:

| Meta | Env var | Unset means |
|---|---|---|
| `app-dcv-sdk-path` | `DCV_SDK_PATH` | `/dcv` |
| `app-root-path` | `ROOT_PATH` | served at `/` |
| `app-backend-url` | `BACKEND_URL` | same origin, which is the only supported deployment |

Metas, and not an in-page assignment to `window`: the document carries no code of its own, so it
can be served under `script-src 'self'` with no hash and no nonce, and `check-classes` fails a
document that gains one. The document also carries `<meta name="referrer" content="no-referrer">`,
and the file server sends the same policy as a header.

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
launch's route matching, `createSubmit`, the document title, the avatar's colour, the whole of
`auth/` and `api/`, and `view/liveView.ts` against a stand-in for the DCV SDK: what the SDK is
given, every way opening can fail, and that no error carries the address. They run in Node; no
component is rendered by a test.

## Checking the response

The gates do not press anything. `docs/principles.md` ("Reviewing a page") names the two checks
that do. They are not scripted in this repository; do them by hand, or with a browser driver,
against a production build (`npx vite build && npx vite preview --port 4173`) with a backend
behind it. The response check loads `/` and `/view/<ref>`, then presses every link and "View
browser" with the requests held and again offline; the targets check measures `/view/<ref>` at
393x852.

Run them when a page, a link or a button that sends a request is added, then ask the ten **Ask**
questions of the page in each condition `docs/principles.md` lists.

## Deploying

`Dockerfile` builds with `npm ci && npm run build` and serves `dist/client` with Static Web
Server on port 80: the document is never cached, `/assets/**` is immutable, every response
carries `Referrer-Policy: no-referrer`, and `public/healthz` is what a gateway's health check
asks for. The DCV SDK is served from `/public/dcv` when the operator mounts it there
(`../README.md`).
