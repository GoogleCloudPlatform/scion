import { describe, expect, it } from 'vitest';
import { CHAT_HOME_PATH, trustedChatHandoffPath } from './voice-chat-handoff.js';

describe('trustedChatHandoffPath', () => {
  it('defaults to Chat home', () => {
    expect(trustedChatHandoffPath()).toBe(CHAT_HOME_PATH);
    expect(trustedChatHandoffPath(null)).toBe('/chat');
  });

  it('accepts a trusted single-slash in-app conversation path', () => {
    expect(trustedChatHandoffPath('/chat/space/p1/thread/t1')).toBe('/chat/space/p1/thread/t1');
    expect(trustedChatHandoffPath('/chat/dm/dm%3Aagent%3Aa%3Auser%3Ab')).toBe(
      '/chat/dm/dm%3Aagent%3Aa%3Auser%3Ab'
    );
  });

  it.each([
    '//evil.example/chat',
    'https://evil.example/chat',
    '/\\evil.example',
    '/chat//x',
    '/chat/../admin',
    '/chat/%2e%2e/admin',
    '/chat/%2F%2Fevil',
    '/chat/x?text=hello',
    '/chat/x#frag',
    '/chat?body=hello',
    '/admin',
    'chat/x',
    '/chat/%',
    '/chat/a b',
    '',
  ])('falls back to Chat home for %s', (candidate) => {
    expect(trustedChatHandoffPath(candidate)).toBe('/chat');
  });
});
