import { describe, expect, it } from 'vitest';
import type { ChatEvent } from '@/api/types';
import { applyEvent, endTurn, failureKey, formatBytes, isEmpty, isImage, newConversation, safeLink, startTurn, type Conversation } from './model';

const run = (c: Conversation, ...events: ChatEvent[]): Conversation => events.reduce(applyEvent, c);
const png = { artifactId: 'a1', name: 'render.png', mediaType: 'image/png', sizeBytes: 2048 };

describe('a conversation', () => {
  it('starts empty and shows the message the moment it is sent', () => {
    const fresh = newConversation('desktop');
    expect(isEmpty(fresh)).toBe(true);
    const sent = startTurn(fresh, 'Render a cube');
    expect(sent.running).toBe(true);
    expect(sent.items).toEqual([{ kind: 'user', id: 1, text: 'Render a cube' }]);
    expect(isEmpty(sent)).toBe(false);
  });

  it('takes its id from the started event and keeps it for later turns', () => {
    let c = run(startTurn(newConversation('desktop'), 'hi'), { type: 'started', conversationId: 'c-1', scenarioId: 'desktop' });
    expect(c.conversationId).toBe('c-1');
    expect(c.accepted).toBe(true);
    c = startTurn(endTurn(c, 'ended'), 'again');
    expect(c.conversationId).toBe('c-1');
  });

  it('joins text deltas into one bubble and starts a new one after a tool call', () => {
    const c = run(
      startTurn(newConversation('research'), 'go'),
      { type: 'textDelta', text: 'Let me ' },
      { type: 'textDelta', text: 'search.' },
      { type: 'toolStarted', callId: 't1', tool: 'web_search', summary: 'Search the web for "x"' },
      { type: 'toolFinished', callId: 't1', tool: 'web_search', summary: '5 results', failed: false },
      { type: 'textDelta', text: 'Done.' },
      { type: 'textDelta', text: '' },
    );
    expect(c.items.map((item) => item.kind)).toEqual(['user', 'assistant', 'tool', 'assistant']);
    expect(c.items[1]).toMatchObject({ text: 'Let me search.' });
    expect(c.items[2]).toMatchObject({ status: 'done', summary: 'Search the web for "x"', result: '5 results' });
    expect(c.items[3]).toMatchObject({ text: 'Done.' });
    // Ids are stable and unique: the page keys its rows by them.
    expect(new Set(c.items.map((item) => item.id)).size).toBe(4);
    expect(c.items[1]?.id).toBe(2);
  });

  it('marks a failed tool call, and shows a finish whose start was never seen', () => {
    const c = run(
      startTurn(newConversation('desktop'), 'go'),
      { type: 'toolStarted', callId: 't1', tool: 'box_execute_command', summary: 'Run sanddesk' },
      { type: 'toolFinished', callId: 't1', tool: 'box_execute_command', summary: 'exit 1', failed: true },
      { type: 'toolFinished', callId: 't9', tool: 'show_file', summary: 'render.png', failed: false },
    );
    expect(c.items[1]).toMatchObject({ status: 'failed', result: 'exit 1' });
    expect(c.items[2]).toMatchObject({ kind: 'tool', callId: 't9', status: 'done', result: 'render.png' });
  });

  it('collects artifacts once each, the watch link and the failure', () => {
    const c = run(
      startTurn(newConversation('research'), 'go'),
      { type: 'artifactAdded', artifact: png },
      { type: 'artifactAdded', artifact: png },
      { type: 'watchLink', url: 'https://view.example.com/view/abc' },
      { type: 'error', reason: 'TIMEOUT', message: 'The turn took too long.' },
      { type: 'unknown' },
      { type: 'done' },
    );
    expect(c.artifacts).toEqual([png]);
    expect(c.watchLink).toBe('https://view.example.com/view/abc');
    expect(c.failure).toEqual({ reason: 'TIMEOUT', message: 'The turn took too long.' });
  });

  it('clears the last failure when the next turn starts', () => {
    const failed = endTurn(run(startTurn(newConversation('desktop'), 'go'), { type: 'error', reason: 'AGENT_FAILED', message: 'x' }), 'ended');
    expect(failed.failure).toBeDefined();
    expect(startTurn(failed, 'again').failure).toBeUndefined();
  });

  it('drops events that arrive when no turn is running', () => {
    const idle = newConversation('desktop');
    expect(applyEvent(idle, { type: 'textDelta', text: 'late' })).toBe(idle);
    expect(endTurn(idle, 'ended')).toBe(idle);
  });
});

describe('the end of a turn', () => {
  const midTool = (): Conversation =>
    run(
      startTurn(newConversation('desktop'), 'go'),
      { type: 'started', conversationId: 'c-1', scenarioId: 'desktop' },
      { type: 'toolStarted', callId: 't1', tool: 'box_execute_command', summary: 'Run sanddesk' },
    );

  it('leaves no tool call spinning', () => {
    const c = endTurn(midTool(), 'ended');
    expect(c.running).toBe(false);
    expect(c.items.at(-1)).toMatchObject({ kind: 'tool', status: 'stopped' });
  });

  it('says so when the reader stopped it', () => {
    const c = endTurn(midTool(), 'stopped');
    expect(c.items.at(-1)).toEqual({ kind: 'note', id: 3, note: 'stopped' });
    expect(c.items.at(-2)).toMatchObject({ kind: 'tool', status: 'stopped' });
  });

  it('takes the bubble back when the server never accepted the turn', () => {
    const c = endTurn(startTurn(newConversation('desktop'), 'hello'), 'rejected');
    expect(c.items).toEqual([]);
    expect(c.running).toBe(false);
  });

  it('keeps the bubble when the turn failed after it was accepted', () => {
    const c = endTurn(run(startTurn(newConversation('desktop'), 'hello'), { type: 'started', conversationId: 'c', scenarioId: 'desktop' }), 'rejected');
    expect(c.items).toHaveLength(1);
  });
});

describe('helpers', () => {
  it('formats a size for a person', () => {
    expect(formatBytes(812)).toBe('812 B');
    expect(formatBytes(1434)).toBe('1.4 KB');
    expect(formatBytes(3.2 * 1024 * 1024)).toBe('3.2 MB');
    expect(formatBytes(Number.NaN)).toBe('');
  });

  it('draws only raster images in the page', () => {
    expect(isImage('image/png')).toBe(true);
    expect(isImage('IMAGE/JPEG; charset=binary')).toBe(true);
    expect(isImage('image/svg+xml')).toBe(false);
    expect(isImage('text/csv')).toBe(false);
  });

  it('accepts only absolute http(s) links', () => {
    expect(safeLink('https://view.example.com/view/abc')).toBe('https://view.example.com/view/abc');
    expect(safeLink('javascript:alert(1)')).toBe('');
    expect(safeLink('/relative')).toBe('');
    expect(safeLink('')).toBe('');
  });

  it('has a sentence for every reason the API names, and none for others', () => {
    for (const reason of ['TURN_IN_PROGRESS', 'SIGN_IN_REQUIRED', 'SCENARIO_NOT_FOUND', 'CONVERSATION_NOT_FOUND']) {
      expect(failureKey(reason)).toMatch(/^chat\.err/);
    }
    for (const reason of ['AGENT_FAILED', 'AGENTBOX_UNAVAILABLE', 'DELEGATION_FAILED', 'TIMEOUT']) {
      expect(failureKey(reason)).toMatch(/^chat\.err/);
    }
    expect(failureKey('SOMETHING_NEW')).toBeUndefined();
    expect(failureKey('toString')).toBeUndefined();
  });
});
