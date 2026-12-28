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
 * Pure offline capability probe and readiness summary helper for the isolated
 * hotword test shell (VM-3C-hotword Slice 3).
 *
 * Performs strictly local browser feature inspection with ZERO microphone
 * permission prompt, ZERO network fetch, and ZERO production bundle impact.
 */

export type PermissionsPolicyStatus = 'allowed' | 'denied' | 'unknown';
export type SecureOriginKind = 'loopback' | 'https' | 'insecure';

export interface HotwordReadinessCheck {
  readonly id:
    | 'secure_context'
    | 'web_locks'
    | 'audio_worklet'
    | 'webassembly_csp'
    | 'permissions_policy_mic'
    | 'broadcast_channel'
    | 'web_audio_sample_rate';
  readonly label: string;
  readonly status: 'pass' | 'fail' | 'warn';
  readonly detail: string;
  readonly required: boolean;
}

export interface SavedHotwordSettingsSummary {
  readonly savedPhrases: readonly string[];
  readonly activePhrase: string;
  readonly phraseSupported: boolean;
  readonly customUnavailablePhrase: string | null;
  readonly sensitivity: 'standard' | 'sensitive' | 'strict';
}

export type DetectorReadinessStatus = 'verified' | 'unverified' | 'unavailable';

export interface DetectorAvailabilitySummary {
  readonly status: DetectorReadinessStatus;
  readonly browserPrerequisitesMet: boolean;
  readonly allRequiredAvailable: boolean;
  readonly secureContext: boolean;
  readonly originKind: SecureOriginKind;
  readonly webLocks: boolean;
  readonly audioWorklet: boolean;
  readonly webAssembly: boolean;
  readonly wasmCspAllowed: boolean;
  readonly permissionsPolicyMic: PermissionsPolicyStatus;
  readonly engineAssetsAvailable: boolean | null;
  readonly mockTransportBound: boolean | null;
  readonly broadcastChannel: boolean;
  readonly webAudioSampleRateHz: number | null;
  readonly blockingReasons: readonly string[];
}

export interface HotwordDeviceReadinessReport {
  readonly readyForLocalHotword: boolean;
  readonly browserPrerequisitesMet: boolean;
  readonly micOpenedForProbe: false;
  readonly savedSettings: SavedHotwordSettingsSummary;
  readonly detectorAvailability: DetectorAvailabilitySummary;
  readonly secureContext: boolean;
  readonly originKind: SecureOriginKind;
  readonly webLocks: boolean;
  readonly audioWorklet: boolean;
  readonly webAssembly: boolean;
  readonly wasmCspAllowed: boolean;
  readonly permissionsPolicyMic: PermissionsPolicyStatus;
  readonly broadcastChannel: boolean;
  readonly webAudioSampleRateHz: number | null;
  readonly blockingReasons: readonly string[];
  readonly advisories: readonly string[];
  readonly checks: readonly HotwordReadinessCheck[];
}

export interface ReadinessProbeEnv {
  readonly isSecureContext?: boolean;
  readonly locationProtocol?: string;
  readonly locationHostname?: string;
  readonly hasWebLocks?: boolean;
  readonly hasAudioWorklet?: boolean;
  readonly hasWebAssembly?: boolean;
  readonly compileMinimalWasm?: () => void;
  readonly permissionsPolicyMic?: PermissionsPolicyStatus;
  readonly engineAssetsAvailable?: boolean | null;
  readonly mockTransportBound?: boolean | null;
  readonly hasBroadcastChannel?: boolean;
  readonly webAudioSampleRateHz?: number | null;
  readonly savedPhrases?: readonly string[];
  readonly sensitivity?: 'standard' | 'sensitive' | 'strict';
}

// Minimal valid WebAssembly module (8-byte magic + version header) used to
// verify CSP allows `'wasm-unsafe-eval'` without fetching any external asset.
const MINIMAL_WASM_MODULE = new Uint8Array([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00]);

function classifyOrigin(
  isSecureContext: boolean,
  protocol: string,
  hostname: string
): SecureOriginKind {
  const host = hostname.toLowerCase();
  if (host === 'localhost' || host === '127.0.0.1' || host === '[::1]') {
    return isSecureContext ? 'loopback' : 'insecure';
  }
  if (protocol === 'https:' && isSecureContext) {
    return 'https';
  }
  return 'insecure';
}

function detectBrowserPermissionsPolicyMic(): PermissionsPolicyStatus {
  if (typeof document === 'undefined') return 'unknown';
  const doc = document as Document & {
    permissionsPolicy?: { allowsFeature?: (feature: string) => boolean };
    featurePolicy?: { allowsFeature?: (feature: string) => boolean };
  };
  const policy = doc.permissionsPolicy ?? doc.featurePolicy;
  if (!policy || typeof policy.allowsFeature !== 'function') {
    return 'unknown';
  }
  try {
    return policy.allowsFeature('microphone') ? 'allowed' : 'denied';
  } catch {
    return 'unknown';
  }
}

function detectBrowserSampleRateHz(): number | null {
  if (typeof AudioContext === 'undefined') return null;
  let ctx: AudioContext | null = null;
  try {
    ctx = new AudioContext();
    const rate = ctx.sampleRate;
    return typeof rate === 'number' && Number.isFinite(rate) && rate > 0 ? rate : null;
  } catch {
    return null;
  } finally {
    if (ctx && typeof ctx.close === 'function') {
      void ctx.close().catch(() => undefined);
    }
  }
}

function detectDefaultEnv(): Required<ReadinessProbeEnv> {
  const isSecureContext =
    typeof globalThis.isSecureContext === 'boolean' ? globalThis.isSecureContext : false;
  const locationProtocol =
    typeof globalThis.location !== 'undefined' ? globalThis.location.protocol : '';
  const locationHostname =
    typeof globalThis.location !== 'undefined' ? globalThis.location.hostname : '';
  const hasWebLocks =
    typeof navigator !== 'undefined' &&
    Boolean(navigator.locks) &&
    typeof navigator.locks.request === 'function';
  const hasAudioWorklet =
    typeof AudioWorkletNode !== 'undefined' ||
    (typeof AudioContext !== 'undefined' && 'audioWorklet' in AudioContext.prototype);
  const hasWebAssembly =
    typeof WebAssembly !== 'undefined' && typeof WebAssembly.Module === 'function';
  const hasBroadcastChannel = typeof BroadcastChannel === 'function';

  return {
    isSecureContext,
    locationProtocol,
    locationHostname,
    hasWebLocks,
    hasAudioWorklet,
    hasWebAssembly,
    compileMinimalWasm: () => {
      // Throws CompileError/EvalError if CSP blocks `'wasm-unsafe-eval'`.
      void new WebAssembly.Module(MINIMAL_WASM_MODULE);
    },
    permissionsPolicyMic: detectBrowserPermissionsPolicyMic(),
    engineAssetsAvailable: null,
    mockTransportBound: null,
    hasBroadcastChannel,
    webAudioSampleRateHz: detectBrowserSampleRateHz(),
    savedPhrases: [],
    sensitivity: 'standard',
  };
}

function summarizeSavedSettings(
  savedPhrases: readonly string[],
  sensitivity: 'standard' | 'sensitive' | 'strict'
): SavedHotwordSettingsSummary {
  if (!savedPhrases || savedPhrases.length === 0) {
    return {
      savedPhrases: [],
      activePhrase: 'Hey Scion',
      phraseSupported: true,
      customUnavailablePhrase: null,
      sensitivity,
    };
  }
  const first = savedPhrases[0].trim();
  const supported = first.toLowerCase() === 'hey scion';
  return {
    savedPhrases: [...savedPhrases],
    activePhrase: first || 'Hey Scion',
    phraseSupported: supported,
    customUnavailablePhrase: supported ? null : first,
    sensitivity,
  };
}

/**
 * Probes local browser capabilities required for isolated on-device hotword
 * testing without prompting for microphone permission or making network calls.
 */
export function probeHotwordDeviceReadiness(
  overrides: ReadinessProbeEnv = {}
): HotwordDeviceReadinessReport {
  const defaults = detectDefaultEnv();
  const isSecureContext = overrides.isSecureContext ?? defaults.isSecureContext;
  const protocol = overrides.locationProtocol ?? defaults.locationProtocol;
  const hostname = overrides.locationHostname ?? defaults.locationHostname;
  const originKind = classifyOrigin(isSecureContext, protocol, hostname);
  const webLocks = overrides.hasWebLocks ?? defaults.hasWebLocks;
  const audioWorklet = overrides.hasAudioWorklet ?? defaults.hasAudioWorklet;
  const webAssembly = overrides.hasWebAssembly ?? defaults.hasWebAssembly;
  const permissionsPolicyMic = overrides.permissionsPolicyMic ?? defaults.permissionsPolicyMic;
  const engineAssetsAvailable =
    overrides.engineAssetsAvailable !== undefined
      ? overrides.engineAssetsAvailable
      : defaults.engineAssetsAvailable;
  const mockTransportBound =
    overrides.mockTransportBound !== undefined
      ? overrides.mockTransportBound
      : defaults.mockTransportBound;
  const broadcastChannel = overrides.hasBroadcastChannel ?? defaults.hasBroadcastChannel;
  const webAudioSampleRateHz =
    overrides.webAudioSampleRateHz !== undefined
      ? overrides.webAudioSampleRateHz
      : defaults.webAudioSampleRateHz;
  const savedSettings = summarizeSavedSettings(
    overrides.savedPhrases ?? defaults.savedPhrases,
    overrides.sensitivity ?? defaults.sensitivity
  );

  let wasmCspAllowed = false;
  if (webAssembly) {
    try {
      const compile = overrides.compileMinimalWasm ?? defaults.compileMinimalWasm;
      compile();
      wasmCspAllowed = true;
    } catch {
      wasmCspAllowed = false;
    }
  }

  const blockingReasons: string[] = [];
  const advisories: string[] = [];

  if (!isSecureContext) {
    blockingReasons.push(
      'Requires a secure context (localhost loopback or HTTPS) for microphone and AudioWorklet access.'
    );
  }
  if (!webLocks) {
    blockingReasons.push(
      'Web Locks API (navigator.locks) is unavailable; cross-tab exclusive ownership fails closed.'
    );
  }
  if (!audioWorklet) {
    blockingReasons.push('AudioWorklet is unavailable in this browser context.');
  }
  if (!webAssembly) {
    blockingReasons.push('WebAssembly is unavailable in this browser.');
  } else if (!wasmCspAllowed) {
    blockingReasons.push(
      "WebAssembly compilation is blocked by Content-Security-Policy (missing 'wasm-unsafe-eval')."
    );
  }
  if (permissionsPolicyMic === 'denied') {
    blockingReasons.push('Permissions-Policy blocks microphone=(self) on this document.');
  } else if (permissionsPolicyMic === 'unknown') {
    advisories.push(
      'Document Permissions-Policy introspection API is unavailable; verify response header includes microphone=(self).'
    );
  }
  const browserPrerequisitesMet = blockingReasons.length === 0;

  if (engineAssetsAvailable === false) {
    blockingReasons.push('Local hotword detector assets are missing or unavailable.');
  } else if (engineAssetsAvailable === null) {
    advisories.push(
      'Local hotword detector assets have not been verified yet (no network fetch performed during offline probe).'
    );
  }
  if (mockTransportBound === false) {
    blockingReasons.push('Isolated local mock transport is not bound.');
  } else if (mockTransportBound === null) {
    advisories.push('Isolated local mock transport binding has not been verified yet.');
  }
  if (!broadcastChannel) {
    advisories.push(
      'BroadcastChannel is unavailable; Web Locks remains the authoritative cross-tab exclusion fence.'
    );
  }
  if (webAudioSampleRateHz === null) {
    advisories.push(
      'WebAudio sample rate could not be read before user gesture; confirm device rate (e.g. 44.1 / 48 kHz) after starting.'
    );
  } else if (webAudioSampleRateHz !== 16000 && webAudioSampleRateHz !== 24000) {
    advisories.push(
      `WebAudio native rate is ${webAudioSampleRateHz} Hz (rational downsampling to 16 kHz KWS / 24 kHz Live applies).`
    );
  }

  const checks: HotwordReadinessCheck[] = [
    {
      id: 'secure_context',
      label: 'Secure context (localhost / HTTPS)',
      status: isSecureContext ? 'pass' : 'fail',
      detail: isSecureContext ? `Secure (${originKind})` : 'Insecure context',
      required: true,
    },
    {
      id: 'web_locks',
      label: 'Web Locks (navigator.locks)',
      status: webLocks ? 'pass' : 'fail',
      detail: webLocks ? 'Supported' : 'Unavailable (fails closed)',
      required: true,
    },
    {
      id: 'audio_worklet',
      label: 'AudioWorklet',
      status: audioWorklet ? 'pass' : 'fail',
      detail: audioWorklet ? 'Supported' : 'Unavailable',
      required: true,
    },
    {
      id: 'webassembly_csp',
      label: "WebAssembly + CSP 'wasm-unsafe-eval'",
      status: webAssembly && wasmCspAllowed ? 'pass' : 'fail',
      detail: !webAssembly
        ? 'WebAssembly unavailable'
        : wasmCspAllowed
          ? 'Allowed'
          : "Blocked by CSP (requires 'wasm-unsafe-eval')",
      required: true,
    },
    {
      id: 'permissions_policy_mic',
      label: 'Permissions-Policy: microphone=(self)',
      status:
        permissionsPolicyMic === 'allowed'
          ? 'pass'
          : permissionsPolicyMic === 'denied'
            ? 'fail'
            : 'warn',
      detail:
        permissionsPolicyMic === 'allowed'
          ? 'Allowed (self)'
          : permissionsPolicyMic === 'denied'
            ? 'Blocked by document policy'
            : 'Introspection unavailable (check HTTP header)',
      required: true,
    },
    {
      id: 'broadcast_channel',
      label: 'BroadcastChannel',
      status: broadcastChannel ? 'pass' : 'warn',
      detail: broadcastChannel ? 'Supported' : 'Unavailable (optional; Web Locks required)',
      required: false,
    },
    {
      id: 'web_audio_sample_rate',
      label: 'WebAudio sample rate',
      status: webAudioSampleRateHz !== null ? 'pass' : 'warn',
      detail:
        webAudioSampleRateHz !== null
          ? `${webAudioSampleRateHz} Hz`
          : 'Unverified before user gesture',
      required: false,
    },
  ];

  const detectorStatus: DetectorReadinessStatus =
    blockingReasons.length > 0
      ? 'unavailable'
      : engineAssetsAvailable === true && mockTransportBound === true
        ? 'verified'
        : 'unverified';

  const detectorAvailability: DetectorAvailabilitySummary = {
    status: detectorStatus,
    browserPrerequisitesMet,
    allRequiredAvailable: detectorStatus === 'verified',
    secureContext: isSecureContext,
    originKind,
    webLocks,
    audioWorklet,
    webAssembly,
    wasmCspAllowed,
    permissionsPolicyMic,
    engineAssetsAvailable,
    mockTransportBound,
    broadcastChannel,
    webAudioSampleRateHz,
    blockingReasons,
  };

  return {
    readyForLocalHotword: detectorStatus === 'verified' && savedSettings.phraseSupported,
    browserPrerequisitesMet,
    micOpenedForProbe: false,
    savedSettings,
    detectorAvailability,
    secureContext: isSecureContext,
    originKind,
    webLocks,
    audioWorklet,
    webAssembly,
    wasmCspAllowed,
    permissionsPolicyMic,
    broadcastChannel,
    webAudioSampleRateHz,
    blockingReasons,
    advisories,
    checks,
  };
}

export function formatDeviceReadinessSummary(report: HotwordDeviceReadinessReport): string {
  const headline = report.readyForLocalHotword
    ? 'Device readiness: Ready for local hotword (verified local detector and bound mock transport; microphone not opened).'
    : report.detectorAvailability.status === 'unavailable'
      ? `Device readiness: Unavailable (${report.blockingReasons.length} blocking issue${
          report.blockingReasons.length === 1 ? '' : 's'
        }; microphone not opened).`
      : report.detectorAvailability.status === 'unverified'
        ? "Browser checks passed. Detector availability hasn't been verified."
        : `Device readiness: Local detector verified, but saved phrase '${report.savedSettings.customUnavailablePhrase}' is unsupported in this lab (microphone not opened).`;
  const settingsLine = `Saved settings: phrase='${report.savedSettings.activePhrase}' (${
    report.savedSettings.phraseSupported ? 'supported' : 'unsupported custom phrase'
  }), sensitivity=${report.savedSettings.sensitivity}`;
  const assetsLine = `Detector assets: ${
    report.detectorAvailability.engineAssetsAvailable === true
      ? 'verified'
      : report.detectorAvailability.engineAssetsAvailable === false
        ? 'missing'
        : 'not checked'
  }`;
  const transportLine = `Isolated mock transport: ${
    report.detectorAvailability.mockTransportBound === true
      ? 'bound'
      : report.detectorAvailability.mockTransportBound === false
        ? 'unbound'
        : 'not checked'
  }`;
  const lines = report.checks.map((c) => `[${c.status.toUpperCase()}] ${c.label}: ${c.detail}`);
  return [headline, settingsLine, assetsLine, transportLine, ...lines].join('\n');
}

export interface PlatformReadinessExpectation {
  readonly platform: 'desktop-chromium' | 'iphone-safari';
  readonly displayName: string;
  readonly physicalMicTested: false;
  readonly loopbackReachable: boolean;
  readonly expectedCapabilities: Readonly<{
    webLocks: string;
    audioWorklet: string;
    wasmCsp: string;
    permissionsPolicyApi: string;
    broadcastChannel: string;
    typicalSampleRateHz: string;
  }>;
  readonly knownLimitations: readonly string[];
}

export const PLATFORM_READINESS_EXPECTATIONS: readonly PlatformReadinessExpectation[] =
  Object.freeze([
    {
      platform: 'desktop-chromium',
      displayName: 'Desktop Chromium (macOS / Linux / Windows)',
      physicalMicTested: false,
      loopbackReachable: true,
      expectedCapabilities: {
        webLocks: 'Supported in secure contexts (127.0.0.1 / localhost / HTTPS)',
        audioWorklet: 'Supported in secure contexts',
        wasmCsp: "Supported when lab shell emits script-src 'wasm-unsafe-eval'",
        permissionsPolicyApi: 'document.permissionsPolicy.allowsFeature("microphone") supported',
        broadcastChannel: 'Supported',
        typicalSampleRateHz: '48000 Hz (44100 Hz on some USB/Bluetooth devices)',
      },
      knownLimitations: [
        'Physical microphone AEC, speaker-to-mic coupling, and Bluetooth HFP/A2DP profile switching are untested.',
        'Hardware 48/44.1 kHz input resampling and room-noise false-wake rates are unverified.',
      ],
    },
    {
      platform: 'iphone-safari',
      displayName: 'iPhone Safari (iOS WebKit)',
      physicalMicTested: false,
      loopbackReachable: false,
      expectedCapabilities: {
        webLocks:
          'Supported on iOS 15.4+ in secure contexts (must verify cross-tab foreground behavior)',
        audioWorklet:
          'Supported on iOS 14.5+ in secure contexts (requires user gesture to resume AudioContext)',
        wasmCsp:
          "Supported when origin emits script-src 'wasm-unsafe-eval' (memory/CPU pressure unverified)",
        permissionsPolicyApi:
          'document.permissionsPolicy introspection unavailable on WebKit (rely on HTTP header + runtime check)',
        broadcastChannel: 'Supported on iOS 15.4+',
        typicalSampleRateHz: '48000 Hz (or 16000/24000 Hz under Bluetooth HFP)',
      },
      knownLimitations: [
        'Cannot reach workstation 127.0.0.1 loopback; any non-loopback HTTPS origin requires an explicit maintainer decision first.',
        'iOS Safari suspends AudioContext/mic tracks aggressively on backgrounding, screen lock, or audio session interruption.',
        'Physical mic, iPhone speaker-to-mic chime/TTS coupling, and WebKit WASM latency are untested.',
      ],
    },
  ]);
