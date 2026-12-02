/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * Attachment filename reduction and client-side collision deduplication for
 * the web chat composer (ptone/scion#10709).
 *
 * Mirrors the hub's delivered-name mapping (`pkg/messaging/attachment_name.go`
 * `ReduceAttachmentName`) and case-insensitive duplicate check
 * (`pkg/hub/attachments_send.go` `duplicateAttachmentRefusal`) so multiple
 * pasted or dropped files with colliding names (e.g. Windows clipboard
 * `image.png`) receive unique names before upload while keeping the hub check
 * as the backstop.
 */

/** Maximum runes in a delivered attachment name (mirrors `messaging.MaxAttachmentNameRunes`). */
export const MAX_ATTACHMENT_NAME_RUNES = 120;

const ATTACHMENT_PREFIX = 'attachment-';

/**
 * Reduces an attachment name to the delivered file name used by the hub and
 * CLI (`pkg/messaging/attachment_name.go` `ReduceAttachmentName`):
 * `[A-Za-z0-9._-]` only (every other Unicode code point becomes `_`),
 * at most 120 runes, and never starting with `.` or `-` (prefixed with
 * `attachment-`). Over-limit names truncate the stem while preserving the
 * final extension when it fits with at least one stem rune.
 */
export function reduceAttachmentName(name: string): string {
  let out = '';
  for (const ch of name) {
    const code = ch.codePointAt(0)!;
    if (
      (code >= 0x61 && code <= 0x7a) || // a-z
      (code >= 0x41 && code <= 0x5a) || // A-Z
      (code >= 0x30 && code <= 0x39) || // 0-9
      code === 0x2e || // .
      code === 0x5f || // _
      code === 0x2d // -
    ) {
      out += ch;
    } else {
      out += '_';
    }
  }
  if (out === '') {
    return 'attachment';
  }
  if (out[0] === '.' || out[0] === '-') {
    out = `${ATTACHMENT_PREFIX}${out}`;
  }
  if (out.length > MAX_ATTACHMENT_NAME_RUNES) {
    const dot = out.lastIndexOf('.');
    if (dot > 0) {
      const ext = out.slice(dot);
      if (ext.length > 1 && ext.length < MAX_ATTACHMENT_NAME_RUNES) {
        return out.slice(0, MAX_ATTACHMENT_NAME_RUNES - ext.length) + ext;
      }
    }
    out = out.slice(0, MAX_ATTACHMENT_NAME_RUNES);
  }
  return out;
}

/**
 * Split a filename into `[stem, ext]` where `ext` includes the leading dot
 * (e.g. `['image', '.png']`). Dotfiles like `.env` and trailing dots like
 * `file.` have no extension (`['.env', '']`, `['file.', '']`).
 */
function splitStemAndExt(name: string): [string, string] {
  const dot = name.lastIndexOf('.');
  if (dot > 0 && dot < name.length - 1) {
    return [name.slice(0, dot), name.slice(dot)];
  }
  return [name, ''];
}

/**
 * Format a numbered candidate name (`stem (n).ext`) while ensuring the
 * disambiguating suffix is not truncated away by `reduceAttachmentName`'s
 * 120-rune delivery limit.
 */
function formatCandidateName(stem: string, ext: string, index: number): string {
  const effectiveStem = stem === '' && ext === '' ? 'attachment' : stem;
  const suffix = ` (${index})`;
  const stemRunes = Array.from(effectiveStem);
  const extRunes = Array.from(ext);
  const prefixLen =
    effectiveStem.startsWith('.') || effectiveStem.startsWith('-') ? ATTACHMENT_PREFIX.length : 0;

  if (prefixLen + stemRunes.length + suffix.length + extRunes.length <= MAX_ATTACHMENT_NAME_RUNES) {
    return `${effectiveStem}${suffix}${ext}`;
  }

  const maxStem = MAX_ATTACHMENT_NAME_RUNES - prefixLen - suffix.length - extRunes.length;
  if (maxStem >= 1) {
    return `${stemRunes.slice(0, maxStem).join('')}${suffix}${ext}`;
  }

  // Extension itself leaves no room for a stem + suffix + full extension under
  // the delivery limit; fall back to truncating the combined name so the
  // suffix remains within the 120-rune delivery window.
  const fullRunes = Array.from(`${effectiveStem}${ext}`);
  const maxFull = Math.max(1, MAX_ATTACHMENT_NAME_RUNES - prefixLen - suffix.length);
  return `${fullRunes.slice(0, maxFull).join('')}${suffix}`;
}

/**
 * Deduplicate incoming `File` objects against `existingNames` (already queued
 * or in-flight attachment names) and against earlier files in the same batch.
 *
 * Non-colliding files are returned untouched (same `File` reference).
 * Colliding files are wrapped in a new `File` with a unique name (`name (2).ext`,
 * `name (3).ext`, etc.) that does not collide case-insensitively either as
 * written or after `reduceAttachmentName`.
 */
export function deduplicateAttachmentFiles(files: File[], existingNames: Iterable<string>): File[] {
  const seenRaw = new Set<string>();
  const seenReduced = new Set<string>();

  const record = (name: string): void => {
    seenRaw.add(name.toLowerCase());
    seenReduced.add(reduceAttachmentName(name).toLowerCase());
  };

  const collides = (name: string): boolean =>
    seenRaw.has(name.toLowerCase()) || seenReduced.has(reduceAttachmentName(name).toLowerCase());

  for (const name of existingNames) {
    record(name);
  }

  return files.map((file) => {
    if (!collides(file.name)) {
      record(file.name);
      return file;
    }

    const [stem, ext] = splitStemAndExt(file.name);
    let index = 2;
    let candidate = formatCandidateName(stem, ext, index);
    while (collides(candidate)) {
      index += 1;
      candidate = formatCandidateName(stem, ext, index);
    }

    record(candidate);
    return new File([file], candidate, {
      type: file.type,
      lastModified: file.lastModified,
    });
  });
}
