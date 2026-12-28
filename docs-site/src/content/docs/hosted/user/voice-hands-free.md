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

## Draft confirmation before sending

Pre-send grounding is enforced by default (controlled by the per-user `voiceConfirmBeforeSending` preference, which defaults to enabled and requires an explicit opt-out acknowledgment to disable): speaking alone never sends an agent message directly. Every spoken send goes through a draft you confirm by selecting **Send** (and Gemini Live sessions use the blank composer instead).

:::caution
If you see *"Draft review isn't available here. Spoken requests may send immediately."*, type your message instead if you need to review it first. Sending from the Voice blank composer is also unavailable until the Hub is updated.
:::

### Reviewing a draft (**Send**, **Edit**, **Cancel**)

When a spoken request produces a draft for an authorized agent, Live adds a **Draft · Not sent** card to the feed with **Send**, **Edit**, **Cancel**, and **Dismiss** controls. Review **To**, **Project**, and **Message** before sending:

- **Send**: Sends the exact displayed message to the listed recipient and project. While in flight the card shows **Sending…** (switching to **Still sending…** after 10 seconds while the send is still in progress), and updates to **Sent to \<recipient\> · \<project\>** once accepted. Spoken phrases never confirm a draft; you must select **Send**.
- **Edit**: **Edit** changes only the text and creates a new draft revision. To change recipients, cancel and start again. Message bodies must be non-empty and at most 4,096 UTF-8 bytes. Select **Save changes** to save the new revision and reset its 2-minute timer, or select **Discard changes** (or press **Escape** while not saving) to leave edit mode without changing the draft.
- **Cancel**: Cancels the active draft (**Canceled · Not sent**). Saying a withdrawal phrase (such as "cancel" or "never mind") also cancels an active draft (**Withdrawn · Not sent**).

At most one draft is active per session; a newer draft replaces the previous one (**Replaced by a newer draft · Not sent**). Unsent drafts expire after about 2 minutes (**Expired · Not sent** — *"Nothing was sent. Ask again by voice."*). Drafts are not restored after a disconnect or page reload: an unsent draft becomes **Not sent · This draft is no longer available**, and an in-flight send becomes **Delivery unconfirmed** without automatic retry.

### Blank composer

When Voice Mode cannot prepare a verified draft from speech, it does not send anything and never pre-fills a guessed recipient or message. Instead, it shows a **Nothing sent** card (*"Nothing was sent. Open the blank composer to choose an authorized recipient and write your message."*) with **Compose message** and **Dismiss** controls.

For Gemini Live audio-only requests, Voice Mode does not auto-send or pre-fill a draft from speech; it shows this **Nothing sent** card instead. Select **Compose message**, choose the recipient, and type your message. The form starts blank:

- It never opens automatically.
- It starts with **no recipient preselected** (*"Choose an authorized agent…"*) and lists only your currently authorized agents under **Authorized recipient**.
- The **Message** field enforces the 4,096-byte UTF-8 limit with a live byte counter and no silent truncation.
- Before sending, **Cancel** (or **Escape**) closes the composer. After you select **Send**, **Stop waiting** closes the composer (*"Stopped waiting. The message may still be sent."*) but can't recall a submitted message.

### Delivery unconfirmed and **Check status**

If a send from either a draft card or the blank composer disconnects or receives no confirmation within 30 seconds, it shows **Delivery unconfirmed** (a draft showing **Still sending…** at 10 seconds is still in progress). If you see **Delivery unconfirmed**, check the conversation before sending again. Voice Mode never resends automatically.

- **Draft cards (Check status)**: An unconfirmed draft card offers **Check status** and **Dismiss**. **Check status**, when available, never resends, and still works after a reconnect. If delivery is confirmed, the card updates to **Sent**. If delivery is still not confirmed, the card stays **Delivery unconfirmed** (*"Delivery still unconfirmed. It may or may not have been sent."*) and offers **Check again**.
- **Blank composer**: An unconfirmed submission offers **Open conversation** and **Dismiss**. If a late confirmation arrives for that submission, it updates once without resending or moving focus:
  - **Sent** — *"Confirmed after timeout. No resend was performed."*
  - **Not sent** — *"This message was not sent. No automatic retry was performed."*
  - **Delivery unconfirmed** — stays unconfirmed; select **Open conversation** to check whether the message arrived.
- **No restored send controls**: Once a draft or submission has settled or timed out, a late update never reopens a dismissed card, never overwrites a newer composer, and never restores send or edit controls on the old card.

### Older browser versions

If your browser is running an older Voice client against an updated Hub and a spoken request requires confirmation, nothing is sent and Voice Mode displays: *"Needs confirmation. Nothing sent. Reload the page to update Voice."* Reload the page to load the updated Voice client.

## When the microphone stops by itself

The microphone is turned off, with a visible reason, and you start it again with a click or keypress. It never resumes on its own.

- **Tab hidden.** Leaving the tab stops capture immediately. Speech you had not finished is discarded; requests already submitted still complete. Spoken replies are held while you are away.
- **Silence.** After about 5 minutes without speech.
- **Connection lost.** If the voice connection drops or audio cannot be sent fast enough.
- **Message too long.** At 90 seconds of continuous speech you see *"Long message — finish to send; recording stops at 1:50"*. Here, finishing sends your **spoken turn** to Voice Mode for processing—it does not send an agent message directly (on a Hub that enforces draft review, agent messages still require selecting **Send** on the draft or using the blank composer). At 1:50 the recording stops and the spoken turn is **not submitted**. Voice Mode never submits or splits a long spoken turn automatically.

## Tips and limits

- Use headphones. Speaker output picked up by the microphone can be mistaken for speech; Voice Mode raises its threshold while it is speaking, but this is not a guarantee.
- Short noises (a cough or a click) are discarded locally.
- Turn boundaries are decided in your browser from sound level, not from what you say. A long pause mid-sentence can end a turn early.
- If the connection is lost with sends in flight, they are shown as **Delivery unconfirmed** and are never re-sent automatically.

## Other Voice Mode capabilities (`hub.voice_mode`)

All shipped Voice Mode capabilities are consolidated under `hub.voice_mode` (only the opt-in `hub.voice_debug_transcript` debug log remains separate; see [Experiments](/scion/reference/experiments/#server-experiments-with-notes)):

- **Personal memory:** Sparse, user-confirmed personal memory with bounded startup hydration and voice-confirmed proposals. Manage, pause, edit, forget, or clear stored entries under **Profile → Voice → Memory**.
- **Proactive updates:** Opted-in users can receive structured updates (`blocker`, `completion`, or `decision`) from agents via `scion message voice-delegate:<user-id> --proactive-kind <kind>` without a prior Voice exchange. Updates appear as cards in Voice Mode and can be spoken automatically. Proactive read-alouds start with a short intro, and long or complex messages are summarized once you confirm; partial summaries state what they cover, and summaries are capped at 4,000 characters.
- **Ask for an update:** On recall items, the guarded **Ask for an update** action sends a single update request to the Hub-held agent destination without duplicating sends.
- **Grouped spoken catch-up and continuity:** Missed replies are summarized as a grouped **Catch-up summary** with source cards while keeping the full replies unplayed below. Session state and playback persist across reconnects and Hub replicas, and played state syncs across browser tabs.
- **Reply lists and playback controls:** Replies are separated into **Pending** and **Previously played** lists, with bulk **Silence & dismiss all pending**, **Silence**, and **Clear played** actions, dedicated recall controls, and a single **Stop** / **Stop playback** control to halt audio playback.
- **Scion Inbox summary:** Ask Live about your Scion Inbox (pending decisions, reviews, agent questions, secret and command requests, and unread conversations) to hear a spoken summary and view a **Scion Inbox** card with a read-only **Refresh** control.
- **Help and direct answers:** Ask "what can you do" to hear a session-aware summary from the capability catalog. Live gives direct answers with their sources and states plainly when an action or source isn't supported.
