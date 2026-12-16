# Principles

This starter decides almost nothing about how a project looks. It holds a project to how it
**treats the person using it**: Jakob Nielsen's ten usability heuristics, each cut down to the
rules that ordinary code does not already keep. Nothing here is about colour, shape or type.

Each section is one heuristic, under its usual number and name:

- its **rules**, numbered `N.x`, each checkable on a running page;
- **Here**: what in this starter already carries it;
- **Ask**: the question a review asks of a page.

## How the ten hang together

| The reader asks | Heuristics |
| --- | --- |
| What is happening? | 1 |
| What does this mean, and what can I do here? | 2, 4, 6, 10 |
| What if I am wrong, or it is? | 3, 5, 9 |
| Is my time and attention respected? | 7, 8 |

When two pull apart:

- **Feedback beats quiet** (1 over 8): every press is answered, with the smallest thing that
  answers it.
- **The word beats the clean screen** (6 over 8): where a glyph may not be understood, show
  the word.
- **Undo beats asking** (3 over 5): a confirmation is for what cannot be undone.
- **Changing the control beats explaining it** (2 and 6 over 10).

## 1. Visibility of system status

**Every press is answered at once, by something already on the device. The network decides
when the content arrives, never whether the press was seen.** Turn the network off and press:
something must change in that frame.

| Within | What the app owes |
| --- | --- |
| 0.1 s | something on screen has changed: always |
| 1 s | the wait has a shape (1.4) |
| 10 s | how far along it is, and a way to leave or cancel |

- **1.1 The first paint needs no bundle.** The document carries the page's frame and the
  skeleton of the page at the address, as plain markup, in the boxes the app will draw. The
  frame is rendered once and stays.
- **1.2 A press on a link is answered in its own frame.** The destination's skeleton replaces
  the page being left; where it names none, the page being left stays, dimmed and not
  pressable. A skeleton is shaped like the page that is coming; a page no shape pictures has
  none.
- **1.3 A button that sends a request is busy from the press** until the answer, and no
  longer: a spinner before its label (in its glyph's place where it has no label), the label
  kept, not dimmed, no second press taken. What follows the answer (a list reloading) does not
  hold it.
- **1.4 A wait is one of three things.** No other spinner, no blank box, and nothing on screen
  is removed in order to refresh it. Before an answer there is no value: a skeleton or a dash,
  never "0", "none" or "all clear".

  | Waiting for | What stands |
  | --- | --- |
  | content never yet on screen | a **skeleton** in its shape |
  | a replacement for content on screen | the old content, **dimmed** in place |
  | the answer to a request the reader sent | the **button's own spinner** |

- **1.5 A control shows the choice at once; only the data waits.** A tab, a filter, a sort, a
  search: the control changes in the press's frame, and the choice in force stays visible
  beside the data it shaped. The control's state and the request it drives are two values; one
  value for both makes the control wait for the answer.
- **1.6 A page says its name**, in the document's title and in a heading.
- **1.7 Nothing shifts when a late thing lands.** Words that come with data reserve their line;
  an image has its size before its pixels; the text face has a fallback with its metrics.

**Here:** the launch (`src/Document.tsx`, `src/lib/launch.ts`); `Shell`'s page box and a route's
`info.skeleton`; `Button`, `Spinner`, `Skeleton`, `createSubmit`; a route's `info.title`, which
`Shell` writes into the document's title in the reader's language (`src/lib/title.ts`), and the
page's `<h1>` in the same words.
**Ask:** with the network off, does every press change something in that frame?

## 2. Match between the system and the real world

- **2.1 A control says what it does**: a verb and its object ("Save changes"), never "OK" or
  "Submit" alone. A lone verb is enough only where its object is the title beside it ("Create"
  under "New item"). A confirmation's button always repeats its action ("Delete project").
- **2.2 In the reader's language and formats.** Every string comes from a dictionary; dates,
  numbers and plurals are formatted for the locale; a language is named in itself.

**Here:** both dictionaries, typed whole (`src/locales/`, `t()`); each language named in its own
script, and `<html lang>` following the choice (`src/stores/i18n.ts`).
**Ask:** would someone who has never seen the code know what each button will do?

## 3. User control and freedom

- **3.1 Back leaves a page, never a filter.** A page's tabs, filters and open menus are state,
  not history. Back and Forward return to a page as it was left.
- **3.2 Everything that opens, closes**: by Escape, by a press outside it, and by a control
  that can be seen. Focus goes back to what opened it.
- **3.3 Nothing the reader made is thrown away.** A form that fails keeps what was typed;
  leaving unsaved work asks first or keeps a draft; the app never clears or reloads on its own.
  A change is kept when it is made: a switch saves on the press (busy while it does, put back
  if it fails), a form has a Save. No control changes only the screen.
- **3.4 Undo before confirm.** What can be undone is done at once and offers Undo. What cannot
  stands apart from the common action, asks first, names what will be lost, and is not what
  Enter presses.
- **3.5 The app never moves the reader.** An answer that arrives late fills its own place or is
  dropped. It never changes the selection, the scroll, the focus or the address.

**Here:** `Popover` (Escape, a press outside, focus back to the trigger); `createSubmit` keeps
what was typed; the mode and the language are kept at the press; the bar works while a page
waits or fails.
**Ask:** from here, how do I get out, and what do I lose if I do?

## 4. Consistency and standards

- **4.1 A link goes somewhere; a button does something.** A place is an anchor with an
  address; an action is a button; a choice is the platform's own control. None is a plain box
  with a click handler: the native element brings the keyboard, focus and a name.
- **4.2 One thing, one component.** The same action has the same word and place on every page,
  and the same kind of wait or failure is drawn by the same component.
- **4.3 The reader's system settings are obeyed**: light or dark, reduced motion, text size,
  language. Followed by default, overridable in the app.

**Here:** one `Button`, one `Failed`, one `Skeleton`; typed `paths` for an anchor's address; the
mode switch is a group of radios; the system's scheme followed until a mode is chosen; reduced
motion honoured by the press, the sweep and the skeleton (`src/styles/index.css`).
**Ask:** does anything here behave differently from the same thing elsewhere, or from the
browser?

## 5. Error prevention

- **5.1 One press, one request.** A double press, Enter and a click together, or the same
  press on a page visited again, sends one.
- **5.2 Nothing is done before the answer.** Closing, clearing and moving on are the effects of
  success, written after the request. A menu may close at the press; its busy state then shows
  on what opened it.
- **5.3 A form helps before it judges.** It offers a choice where the answers are known, says
  the format it wants before the reader types, and keeps its label visible. A placeholder is
  not a label; a label that rests in the empty field and moves aside is one, and a search field
  may be named by its glyph. A field is judged when the reader has finished it, never while
  they type. An Enter that is choosing a candidate in an input method is not a submit.

**Here:** `createSubmit`'s re-entry guard, and its task's lines after the `await`; a busy
`Button` takes no press.
**Ask:** what is the easiest mistake to make on this page, and what stops it?

## 6. Recognition rather than recall

- **6.1 What can be done is visible**: on screen, or one press away behind a named control.
  Nothing is reachable only by hover, a long press, a swipe or a shortcut; what a hover reveals
  stands at rest on a device that cannot hover.
- **6.2 A control with no text has a name**, for assistive technology and as a tooltip.
- **6.3 An empty place says what belongs there**, and the one action that starts it. A list a
  filter emptied says so, and offers to clear the filter.

**Here:** the avatar and the mode's three glyphs have names (`ProfileMenu.tsx`); the menu is a
dialog with a name, and the avatar and the Language row say whether what they open is open
(`aria-expanded`).
**Ask:** what must the reader remember here, that the screen could have shown?

## 7. Flexibility and efficiency of use

- **7.1 A control is large enough for a thumb**: 44 by 44 CSS pixels on a touch screen, and the
  page never scrolls sideways.
- **7.2 What was shown comes back at once.** A page or a list already seen is shown again from
  what is in hand and brought up to date in place, never from a skeleton.
- **7.3 One question, one request.** A press is one request; several choices in one handler
  are one; two parts of a page asking the same thing share one; what is not on screen yet, or
  is not on this page at all, asks for nothing. No build sees a wrong count: open the network
  panel.
- **7.4 A load has a budget.** Nothing holds the main thread for more than 50ms; a page's code
  is its own chunk; code may be fetched ahead of a press, data is not; fonts are cut to what is
  drawn; what ships is counted on every build.
- **7.5 Motion never makes the reader wait.** An animation answers a press, ends within about
  0.3s, and the next press is taken while it runs. Nothing moves to draw the eye.

**Here:** controls 44px tall, a small one's region grown to 44; a page's chunk split from the
entry; the sizes printed by `scripts/check-classes.mjs`.
**Ask:** is the frequent thing fast, on a phone with one thumb?

## 8. Aesthetic and minimalist design

Not a style: what the reader does not need here costs them what they do. Most of it is
judgment; one rule is not.

- **8.1 Do not interrupt.** Nothing covers the page that the reader did not open. What a line
  in place can say is not a dialog, and a wait is not an overlay. A message that leaves by
  itself and covers nothing in use (a toast) is not an interruption.

**Here:** no dialog, no toast layer, no boot loader; the bar's failures are a notice in the
page, not over it.
**Ask:** what on this screen could go without the reader missing it?

## 9. Help users recognize, diagnose, and recover from errors

- **9.1 A failure is never silent**: not a line in the console, not a blank box, not a button
  that stops. Nor is it shown as an answer: a read that failed is not "nothing here", "0",
  "off", "signed out" or "all clear", and nothing says "done" that was not done. Being offline
  is an ordinary state.
- **9.2 It is said where the reader is looking**: above the button that sent the request, in
  the box of the page that could not load, on the field that is wrong. As an alert, never by
  colour alone. The button is at rest again and still says what it does.
- **9.3 It says what happened, in the reader's words**: no server answered; the server
  refused, and why; this field needs that; this is not here. A code or a stack trace is a
  detail under the sentence, never the message.
- **9.4 Recovery is one press.** "Try again" sends the same request again; a wrong field takes
  the focus; a place that is not there links to one that is. No error is a dead end.
- **9.5 What is in hand is kept**: what was typed, what was loaded (under the notice), and the
  rest of the app.
- **9.6 The failure comes after the attempt was seen.** One sooner than 600ms after the press
  waits until then: offline, a request fails in a millisecond. A success is never held.

**Here:** `Failed`; `createSubmit`'s `error()`, `retry()` and its 600ms; `failureOf`, which tells
no answer from a refusal; the boundary in `Shell` for a page that could not be loaded; the
catch-all route (`src/routes/[...404].tsx`), which says an address is not there and links home.
**Ask:** when this fails, does the reader know what happened, lose nothing, and have one press
to recover?

## 10. Help and documentation

- **10.1 Help stands where the question arises**: a hint under the field, the reason on a
  control that cannot be used. Not on another page.
- **10.2 The app says what it needs.** Script off, a browser too old, a permission not given: a
  sentence in place, with the remedy.

**Here:** with script off, the document says the app needs JavaScript (`Document.tsx`).
**Ask:** where would someone new get stuck, and what does the screen say there?

## Reviewing a page

Two checks are mechanical and worth scripting with a browser driver (the scripts are not part of
this repository). Both run against `npx vite preview` of a production build, in a browser of the
check's own:

| Check | Holds |
| --- | --- |
| Response: load each path, then press every link and each button that sends a request, once with its requests held and once offline | 1.1 to 1.3; 9.1, 9.4, 9.6, and that 9.2's notice is an alert |
| Targets: measure every control below the bar at a phone's width (393x852) | 7.1, and no sideways scroll |

The rest is a person asking the ten **Ask** questions of the page, once in each condition:
network off, network slow, keyboard alone, a phone's width, a touch screen at a desktop's
width, reduced motion, the second language, and the network panel open (7.3). Network off
finds the most: every read fails, so a page that still looks normal (an empty list, a zero, a
switch that is off) is showing a failure as an answer (9.1). A finding that loses the reader's
work or leaves them no way forward is fixed before the page ships.

## What this starter leaves to the project

It has one page and no form, so these rules are carried by nothing yet:

- **A form** (5.3): Enter during composition is `lib/keys.ts`.
- **Undo** (3.4): there is no toast layer to offer it from.
- **Unsaved work** (3.3), **a list and its controls** (1.5, 7.2, 7.3), **an empty place**
  (6.3), **a job longer than ten seconds**.
