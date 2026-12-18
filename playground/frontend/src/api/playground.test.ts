import { describe, expect, it } from 'vitest';
import {
  decodeArtifact,
  decodeBase64,
  decodeChatEvent,
  decodeCloseBoxesResponse,
  decodeGetArtifactResponse,
  decodeListOpenBoxesResponse,
  decodeListScenariosResponse,
  decodeOpenDesktopResponse,
} from './types';

describe('playground.v1 decoders', () => {
  it('restores the defaults proto3 JSON omits in a scenario list', () => {
    expect(decodeListScenariosResponse({})).toEqual({ scenarios: [] });
    expect(
      decodeListScenariosResponse({ scenarios: [{ scenarioId: 'desktop', title: 'Desktop' }, { starterPrompts: ['a', 1, 'b'] }] }),
    ).toEqual({
      scenarios: [
        { scenarioId: 'desktop', title: 'Desktop', description: '', starterPrompts: [], component: '' },
        { scenarioId: '', title: '', description: '', starterPrompts: ['a', 'b'], component: '' },
      ],
    });
  });

  it('reads a scenario as a Box: its name, the component behind it, and the order the backend gave', () => {
    const { scenarios } = decodeListScenariosResponse({
      scenarios: [
        { scenarioId: 'code-interpreter-box', title: 'Code Interpreter Box', component: 'AgentCore Code Interpreter', starterPrompts: ['a'] },
        { scenarioId: 'tool-box', title: 'Tool Box', component: 'AgentCore Gateway + Policy', description: 'Enterprise tools' },
        { scenarioId: 'research-desk', title: 'Research desk', component: 7 },
      ],
    });
    expect(scenarios.map((s) => [s.title, s.component])).toEqual([
      ['Code Interpreter Box', 'AgentCore Code Interpreter'],
      ['Tool Box', 'AgentCore Gateway + Policy'],
      ['Research desk', ''],
    ]);
  });

  it('reads whichever member of the event oneof is set', () => {
    expect(decodeChatEvent({ started: { conversationId: 'c-1', scenarioId: 'research' } })).toEqual({
      type: 'started',
      conversationId: 'c-1',
      scenarioId: 'research',
    });
    expect(decodeChatEvent({ textDelta: { text: 'hi' } })).toEqual({ type: 'textDelta', text: 'hi' });
    expect(decodeChatEvent({ textDelta: {} })).toEqual({ type: 'textDelta', text: '' });
    expect(decodeChatEvent({ toolStarted: { callId: 't1', tool: 'web_search', summary: 's' } })).toEqual({
      type: 'toolStarted',
      callId: 't1',
      tool: 'web_search',
      summary: 's',
    });
    // `failed: false` is a default and is omitted on the wire.
    expect(decodeChatEvent({ toolFinished: { callId: 't1', tool: 'web_search' } })).toEqual({
      type: 'toolFinished',
      callId: 't1',
      tool: 'web_search',
      summary: '',
      failed: false,
    });
    expect(decodeChatEvent({ toolFinished: { callId: 't1', failed: true } })).toMatchObject({ failed: true });
    expect(decodeChatEvent({ watchLink: { url: 'https://v.example.com/view/x' } })).toEqual({
      type: 'watchLink',
      url: 'https://v.example.com/view/x',
    });
    expect(decodeChatEvent({ error: { reason: 'TIMEOUT', message: 'm' } })).toEqual({ type: 'error', reason: 'TIMEOUT', message: 'm' });
    // An empty message is still a set member.
    expect(decodeChatEvent({ done: {} })).toEqual({ type: 'done' });
  });

  it('reads an open box: its kind and state by name, its time as a number', () => {
    expect(
      decodeChatEvent({
        boxOpened: { boxId: 'b-1', kind: 'BOX_KIND_CUSTOM_IMAGE', name: 'desktop', state: 'BOX_STATE_OPEN', openTime: '2026-12-16T10:00:00Z' },
      }),
    ).toEqual({
      type: 'boxOpened',
      box: { boxId: 'b-1', kind: 'customImage', name: 'desktop', state: 'open', openTime: Date.parse('2026-12-16T10:00:00Z') },
    });
    // A kind a newer backend added is still a box; a missing state or time has a default.
    expect(decodeChatEvent({ boxOpened: { boxId: 'b-2', kind: 'BOX_KIND_SOMETHING_NEW' } })).toEqual({
      type: 'boxOpened',
      box: { boxId: 'b-2', kind: 'unknown', name: '', state: 'open', openTime: 0 },
    });
    expect(decodeChatEvent({ boxClosed: { boxId: 'b-1' } })).toEqual({ type: 'boxClosed', boxId: 'b-1' });
    expect(decodeChatEvent({ boxClosed: {} })).toEqual({ type: 'boxClosed', boxId: '' });
  });

  it('reads the list of open boxes and the answer of a close, with what proto3 JSON omits', () => {
    expect(decodeListOpenBoxesResponse({})).toEqual({ boxes: [] });
    const { boxes } = decodeListOpenBoxesResponse({
      boxes: [
        { boxId: 'b-1', kind: 'BOX_KIND_CODE_INTERPRETER', name: 'code', state: 'BOX_STATE_STARTING' },
        { boxId: 'br-1', kind: 'BOX_KIND_BROWSER', state: 'BOX_STATE_CLOSING' },
        { boxId: 'sub-1', kind: 'BOX_KIND_SUB_AGENT', name: 'assistant' },
        { kind: 'BOX_KIND_BROWSER' },
      ],
    });
    // A box without an id cannot be closed or told apart: it is not listed.
    expect(boxes.map((box) => [box.boxId, box.kind, box.state])).toEqual([
      ['b-1', 'codeInterpreter', 'starting'],
      ['br-1', 'browser', 'closing'],
      ['sub-1', 'subAgent', 'open'],
    ]);
    expect(decodeCloseBoxesResponse({})).toEqual({ closedBoxIds: [], failedBoxIds: [] });
    expect(decodeCloseBoxesResponse({ closedBoxIds: ['b-1'], failedBoxIds: ['br-1', 7] })).toEqual({
      closedBoxIds: ['b-1'],
      failedBoxIds: ['br-1'],
    });
  });

  it('reads the address of a desktop and nothing else of the answer', () => {
    expect(decodeOpenDesktopResponse({})).toEqual({ url: '' });
    expect(
      decodeOpenDesktopResponse({ url: 'https://8081-b-1.boxes.example.com/vnc.html?ticket=t', expireTime: '2026-12-17T10:01:00Z' }),
    ).toEqual({ url: 'https://8081-b-1.boxes.example.com/vnc.html?ticket=t' });
    expect(decodeOpenDesktopResponse({ url: 7 })).toEqual({ url: '' });
  });

  it('ignores an event it does not know', () => {
    expect(decodeChatEvent({ somethingNewer: {} })).toEqual({ type: 'unknown' });
    expect(decodeChatEvent(null)).toEqual({ type: 'unknown' });
  });

  it('reads an int64 size written as a string', () => {
    expect(decodeArtifact({ artifactId: 'a', name: 'r.png', mediaType: 'image/png', sizeBytes: '2048' }).sizeBytes).toBe(2048);
    expect(decodeChatEvent({ artifactAdded: { artifactId: 'a' } })).toEqual({
      type: 'artifactAdded',
      artifact: { artifactId: 'a', name: '', mediaType: '', sizeBytes: 0 },
    });
  });

  it('decodes bytes from base64, standard or URL-safe, padded or not', () => {
    expect([...decodeBase64('AQID')]).toEqual([1, 2, 3]);
    expect([...decodeBase64('+/8=')]).toEqual([251, 255]);
    expect([...decodeBase64('-_8')]).toEqual([251, 255]);
    expect(decodeBase64(undefined).length).toBe(0);
    expect(decodeBase64('not base64 !').length).toBe(0);
    const got = decodeGetArtifactResponse({ artifact: { artifactId: 'a', name: 'x.bin' }, data: 'AQID' });
    expect(got.artifact.name).toBe('x.bin');
    expect([...got.data]).toEqual([1, 2, 3]);
  });
});
