/**
 * Deliberate Live -> Chat handoff helpers (ptone/scion#12763).
 *
 * The handoff carries no text: the destination is a fixed in-app path, never a
 * URL with message content, a prefill or a queued message, so Chat drafts are
 * never read or overwritten.
 */

/** Chat home, used whenever no trusted conversation path is available. */
export const CHAT_HOME_PATH = '/chat';

// Same-origin, single-slash, no query/fragment, only path-safe characters.
const SAFE_CHAT_PATH = /^\/chat(?:\/[A-Za-z0-9._~%-]+)*$/;

/**
 * Returns `candidate` only when it is a trusted single-slash in-app Chat path;
 * otherwise Chat home. Protocol-relative (`//host`), absolute URLs, backslashes,
 * dot segments, queries and fragments all fall back to Chat home.
 */
export function trustedChatHandoffPath(candidate?: string | null): string {
  if (typeof candidate !== 'string' || candidate.length === 0 || candidate.length > 512) {
    return CHAT_HOME_PATH;
  }
  if (!SAFE_CHAT_PATH.test(candidate)) return CHAT_HOME_PATH;
  let decoded: string;
  try {
    decoded = decodeURIComponent(candidate);
  } catch {
    return CHAT_HOME_PATH;
  }
  if (decoded.includes('//') || decoded.includes('\\') || decoded.split('/').includes('..')) {
    return CHAT_HOME_PATH;
  }
  if (decoded.split('/').includes('.')) return CHAT_HOME_PATH;
  return candidate;
}
