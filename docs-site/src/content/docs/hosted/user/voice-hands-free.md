---
title: Voice Mode Hands-Free Turns (Experimental)
description: Keep the microphone open in Voice Mode and let Scion end each message when you pause.
---

By default, Voice Mode (labeled **Live** / **Live Assistant** in the web UI, with **Return to Live** links when navigated away) captures one spoken turn per microphone activation: you hold to talk (press-to-talk) or press to start and press again to finish (press-to-toggle). **Hands-free turn detection** is an opt-in experiment for press-to-toggle. You press the microphone once, keep talking in natural sentences, and Live ends each turn when you pause. The microphone stays open for your next request.

:::caution
Voice Mode and hands-free turn detection are experimental and **off by default**. Both are controlled by the `hub.voice_mode` experiment (plus your own preference for hands-free turns). See [Experiments](/scion/reference/experiments/).
:::

## Turn it on

1. A Hub admin enables `hub.voice_mode`.
2. Open **Profile → Microphone / Voice**, set the activation mode to **Press-to-toggle**, and switch on **End my turn automatically when I pause**. The switch only appears while the experiment is on. Save your preferences.

Saving preferences never opens the microphone. Hands-free mode applies only to press-to-toggle; press-to-talk and hotword mode are unchanged. If the experiment is off, or the Hub does not grant the `auto_turns` capability for a session, Voice Mode behaves as a normal press-to-toggle.

## What you see

While hands-free is active, the toolbar microphone shows its status with a colored dot (matching the status key on the Voice page, where the status pill shows **Mic on**):

| Status | Indicator | Meaning |
| :--- | :--- | :--- |
| **Listening** | Orange ring | The microphone is open and waiting for you to speak. |
| **Sending audio** | Red dot | Speech is being captured; a pause of about 1.2 seconds ends the spoken turn. While a finished turn is being processed, the microphone stays open so you can keep talking. |

The toolbar shows text beside the microphone only when it stops on its own (to explain why). There is one control, the microphone button. It does not grow extra buttons:

- **Click the microphone (or press Space)** to finish. If you are mid-sentence, what you have said is submitted once as a spoken turn and the microphone turns off. If you are between turns, the microphone simply turns off and nothing extra is submitted. If Voice Mode has just ended a turn for you at the same moment, it is still submitted only once.
- **Escape** discards what you are saying and turns the microphone off.

Nothing keeps recording after either. Requests that were already submitted are not affected by either.

Screen readers announce when listening starts, when a request is processing and finished, long-message warnings, and when the microphone stops and why.

## Spoken confirmation before sending

Pre-send confirmation is enforced by default (controlled by **Profile → Voice → Confirm before sending**, stored as `voiceConfirmBeforeSending`, which defaults to on and requires an explicit opt-out acknowledgment to disable). Hub admins can also enforce confirmation for every user via `require_confirmation` in **Admin → Voice** (reported to clients as `confirm_hub_required` on `GET /api/v1/voice/voices`; see [Admin Settings — Voice Mode](/scion/reference/admin-settings/#voice-mode-voice)). Hub policy can only require confirmation—it never forces immediate delivery.

When confirmation applies, Live negotiates spoken confirmation (`spoken_confirm_v1`) with the Hub and confirms sends **by voice**: Live reads the recipient and message aloud and waits for your spoken confirmation before sending. The former typed draft composer, inline **Edit** controls, blank composer, and **Ask for an update** controls are removed in favor of handing off to **Chat**.

- **Handing off to Chat:** Switching to Chat stops microphone capture, closes the Live session so any pending spoken approval lapses, and clears sensitive captions.
- **When the provider cannot verify spoken sends:** If the Hub's configured voice provider cannot verify spoken sends, Live shows a single text-only notice once per session—*"You can’t send messages by voice with this provider. Use Chat to send a message."*—without playing audio or dispatching a send, while leaving non-send voice features (such as replies and summaries) working.
- **Unconfirmed delivery:** If the connection drops while a send is in flight, Live displays *"Delivery unconfirmed. It may or may not have been sent."* and never resends automatically. Check the conversation in Chat before sending again.
- **Hub version mismatch:** If a Hub does not grant `spoken_confirm_v1`, the browser refuses to open a send-capable microphone stream and displays: *"This Hub can't confirm spoken sends with this app version. Live won't listen, and nothing was sent."*

## When the microphone stops by itself

The microphone is turned off, with a visible reason, and you start it again with a click or keypress. It never resumes on its own.

- **Tab hidden.** Leaving the tab stops capture immediately. Speech you had not finished is discarded; requests already submitted still complete. Spoken replies are held while you are away.
- **Silence.** After about 5 minutes without speech.
- **Connection lost.** If the voice connection drops or audio cannot be sent fast enough.
- **Message too long.** At 90 seconds of continuous speech you see *"Long message — finish to send; recording stops at 1:50"*. Here, finishing sends your **spoken turn** to Voice Mode for processing—it does not send an agent message directly (when confirmation is active, agent messages still require spoken confirmation). At 1:50 the recording stops and the spoken turn is **not submitted**. Voice Mode never submits or splits a long spoken turn automatically.

## Tips and limits

- Use headphones. Speaker output picked up by the microphone can be mistaken for speech; Voice Mode raises its threshold while it is speaking, but this is not a guarantee.
- Short noises (a cough or a click) are discarded locally.
- Turn boundaries are decided in your browser from sound level, not from what you say. A long pause mid-sentence can end a turn early.
- If the connection is lost with sends in flight, they are shown as **Delivery unconfirmed** and are never re-sent automatically.

## Other Voice Mode capabilities (`hub.voice_mode`)

All shipped Voice Mode capabilities are consolidated under `hub.voice_mode` (only the opt-in `hub.voice_debug_transcript` debug log remains separate; see [Experiments](/scion/reference/experiments/#server-experiments-with-notes)):

- **Personal memory:** Sparse, user-confirmed personal memory with bounded startup hydration and voice-confirmed proposals. Manage, pause, edit, forget, or clear stored entries under **Profile → Voice → Memory**.
- **Proactive updates:** Opted-in users can receive structured updates (`blocker`, `completion`, or `decision`) from agents via `scion message voice-delegate:<user-id> --proactive-kind <kind>` without a prior Voice exchange. In **Profile → Voice**, you can limit proactive updates to selected agents using the searchable **+ Add agent** picker. Updates appear as cards in the unified **Interactions** history and can be spoken automatically—a quiet, visible Live page with the microphone off still receives proactive playback. Eligible new single updates and digest batches play a short nonverbal arrival cue before speech (deduplicated across retries and reconnects), then start with a short intro and speak authorized Update previews. On any item—including card-only and catch-up items (even from a muted source, without unmuting it)—you can click **Play** to unlock suspended browser audio output and hear it immediately; manual Play reconciles that single item without advancing the updates feed cursor past unseen updates. Voice sessions also track your live authorized unread updates count separately from pending replies, and `"updates"` requests route to Updates rather than selecting a pending reply.
- **Spoken reply summaries:** When a Hub admin configures a dedicated reply renderer, eligible single linked replies can be rendered as concise spoken summaries. Partial summaries state what they cover: the reply-body input limit is 4,000 runes, model generation is limited to 160 tokens, and accepted summary output is at most 420 runes and at most 3 sentences.
- **Captions, History, Pending status, and rate-limit notices:** Ordinary turns stay in captions, clean already-accepted delivery receipts collapse into **History**, and **Pending** status explains why an update is waiting. A device-local **Clear history** action in **History** hides old completed receipts on the current browser without deleting server-side history. When speech synthesis, Help speech, delivery receipts, or recall playback is unavailable, Live shows **Audio unavailable** (for example **Pending · Audio unavailable** or **Played · Audio unavailable**) instead of playing a bundled stand-in line. When your per-user voice turn budget is exhausted, Live shows *"Voice is temporarily unavailable. Nothing was sent."* if planning is refused before action, or *"I can’t read that aloud right now."* alongside the caption-only answer if a read-only answer's speech is refused, with a display-only **Audio unavailable** status and no stock speech.
- **Unified Interactions history, serialized playback, and backlog summary:** Replies and proactive updates appear together in a single newest-first chronological **Interactions** history (with bulk **Silence & dismiss all pending**, **Silence**, and **Clear played** actions, dedicated recall controls, and a single **Stop** / **Stop playback** control to halt audio). Incoming arrivals play back serially so overlapping replies and updates do not talk over each other. When multiple unplayed replies arrived before you connected, Live reads an unplayed backlog **Catch-up summary** organized by sender and project (drawn from a shared per-Hub budget) with source cards while keeping the full replies unplayed below. While this device is muted (**Mute this device**), automatic and unlabeled replies stay quiet while manual **Play** remains available. Session state and playback persist across reconnects and Hub replicas, and played state syncs across browser tabs; select **Listen here** under **Connect** to explicitly claim single-device playback ownership for the current browser tab. Ask *"What's pending?"* for a spoken overview of the queue.
- **Cross-conversation source links and recall re-authorization:** When an agent sends a Live reply or proactive update with `--reply-to <message-id>` citing an authorized message from another native chat conversation (project thread or DM), Live stores a reference (not a copy) and shows an **In reply to** link with a short excerpt that disappears if access to the cited message is later revoked. Cited sources for verified reply recall are likewise re-authorized live before playback.
- **Scion Inbox summary:** Ask Live about your Scion Inbox (pending decisions, reviews, agent questions, secret and command requests, and unread conversations) to hear a spoken summary and view a **Scion Inbox** card with a read-only **Refresh** control. Ambiguous Inbox answers (such as when the provider cannot verify speech for Inbox access) include an explicit **Open Scion Inbox** link without auto-opening it.
- **Help and direct answers:** Ask "what can you do" to hear a session-aware summary from the capability catalog. Turns that don't send anything receive a spoken answer matching the caption without invented causes (and can offer to pass the question to an agent), and unclear recall questions receive a spoken clarification or a safe fallback.
- **Debug transcripts (`hub.voice_debug_transcript`):** When a Hub admin also enables `hub.voice_debug_transcript` (off by default), users can start an opt-in, owner-only, time-limited debug transcript capture from the `/voice` status card (and manage privacy controls under **Profile → Voice**). Captures are held strictly in Hub process memory (never written to disk, logs, metrics, or telemetry; no raw audio and no admin read path), stop permanently if the experiment, consent, or session standing changes, and expire automatically (15-minute default capture window, 60-minute retention).
