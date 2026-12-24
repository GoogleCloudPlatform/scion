---
title: Voice Mode Hands-Free Turns (Experimental)
description: Keep the microphone open in Voice Mode and let Scion end each message when you pause.
---

By default, Voice Mode captures one spoken turn per microphone activation: you hold to talk (press-to-talk) or press to start and press again to finish (press-to-toggle). **Hands-free turn detection** is an opt-in experiment for press-to-toggle. You press the microphone once, keep talking in natural sentences, and Voice Mode ends each turn when you pause. The microphone stays open for your next request.

:::caution
Voice Mode and hands-free turn detection are experimental and **off by default**. Both are controlled by the `hub.voice_mode` experiment (plus your own preference for hands-free turns). See [Experiments](/scion/reference/experiments/).
:::

## Turn it on

1. A Hub admin enables `hub.voice_mode`.
2. Open **Profile → Microphone / Voice**, set the activation mode to **Press-to-toggle**, and switch on **End my turn automatically when I pause**. The switch only appears while the experiment is on. Save your preferences.

Saving preferences never opens the microphone. Hands-free mode applies only to press-to-toggle; press-to-talk and hotword mode are unchanged. If the experiment is off, or the Hub does not grant the `auto_turns` capability for a session, Voice Mode behaves as a normal press-to-toggle.

## What you see

While hands-free is active, the toolbar microphone shows a short status next to it:

| Status | Meaning |
| :--- | :--- |
| **Listening for speech** | The microphone is open and waiting for you to speak. On the Voice page the status pill shows the same words (in green, not the orange "On device" of a single manual turn). |
| **Hearing you** | You are speaking; a pause of about 1.2 seconds ends the turn. |
| **Processing** | A spoken turn was submitted to the Hub and its result has not arrived yet. The microphone stays open, so you can keep talking. |

There is one control, the microphone button. It does not grow extra buttons:

- **Click the microphone (or press Space)** to finish. If you are mid-sentence, what you have said is submitted once for processing and the microphone turns off. If you are between turns, the microphone simply turns off and nothing extra is submitted. If Voice Mode has just ended a turn for you at the same moment, it is still submitted only once.
- **Escape** discards what you are saying and turns the microphone off.

Nothing keeps recording after either. Requests that were already submitted are not affected by either.

Screen readers announce when listening starts, when a request is processing and finished, long-message warnings, and when the microphone stops and why.

## Draft confirmation before sending

Spoken requests to message an agent are **draft-confirm only** — Voice Mode does not send a message to an agent automatically from speech.

### Reviewing a draft (**Send**, **Edit**, **Cancel**)

When a spoken request is grounded in verified user-input transcription and resolves to a single authorized agent, Voice Mode adds a **Draft · Not sent** card to the Voice feed showing **To:** (recipient), **Project:**, and **Message:**, along with **Send**, **Edit**, **Cancel**, and **Dismiss** controls:

- **Send**: Consumes that draft revision once, re-checks authorization for the pinned recipient, and dispatches the exact displayed message body. While in flight the card shows **Sending…** (switching to **Still sending…** after 10 seconds), and updates to **Sent to \<recipient\> · \<project\>** once accepted. Spoken phrases never confirm a draft; you must click **Send**.
- **Edit**: Opens an inline **Message** field to change the message text only (the recipient and project remain pinned). Message bodies must be non-empty and at most 4,096 UTF-8 bytes. Clicking **Save changes** creates a new draft revision with a new confirmation token, resets the 2-minute expiry timer, and invalidates earlier revisions. Clicking **Discard changes** (or pressing **Escape** while not saving) exits edit mode without changing the draft.
- **Cancel**: Cancels the active draft (**Canceled · Not sent**). Saying a withdrawal phrase (such as "cancel" or "never mind") also cancels an active draft (**Withdrawn · Not sent**).

At most one draft is active per session; a newer draft replaces the previous one (**Replaced by a newer draft · Not sent**). Unsent drafts expire after about 2 minutes (**Expired · Not sent** — "Nothing was sent. Ask again by voice."). Drafts are session-scoped and are not restored after a disconnect or page reload: an unsent draft becomes **Not sent · This draft is no longer available**, and an in-flight send becomes **Delivery unconfirmed** without automatic retry.

### Blank composer

When a provider proposes a send without verified user-input transcription, Voice Mode does not send and never pre-fills a model-guessed recipient or message body. Instead, when the session supports drafts, the Hub sends a content-free offer card (**Nothing sent** — "Nothing was sent. Open the blank composer to choose an authorized recipient and write your message.") with **Compose message** and **Dismiss** controls.

Clicking **Compose message** opens the blank composer:

- It never opens automatically on Hub events.
- It starts blank with **no recipient preselected** ("Choose an authorized agent…") and populates the **Authorized recipient** picker only from your currently authorized agents.
- The **Message** field enforces the 4,096-byte UTF-8 limit with a live byte counter and no silent truncation.
- Clicking **Send** submits over the active Voice WebSocket; clicking **Cancel** (or **Stop waiting** while submitting, or pressing **Escape**) closes the composer.

### Gemini Live behavior

Voice Mode is **draft-confirm only** across providers. On Gemini Live, audio-only turns do not provide turn-bound verified user-input transcription, so Gemini marks input transcription as `Unavailable` when unbound. As a result, Gemini Live does not auto-send or auto-populate a named draft from speech; when Gemini proposes a send on a session with the `draft` capability, the Hub presents the content-free blank composer offer instead so you can pick an authorized recipient and write the message yourself.

### Delivery unconfirmed, **Check status**, and late confirmations

When the Hub or browser cannot confirm whether a send was delivered (for example, a lost receipt, a 30-second timeout, or a disconnect while sending), dispatch receipts and cards show **Delivery unconfirmed** ("Delivery unconfirmed. It may or may not have been sent.", or with voice continuity active, "Delivery unconfirmed. It may or may not have been sent. Check the conversation before sending again."). Voice Mode never re-sends automatically and does **not** promise automatic reconciliation.

- **Draft cards (Check status)**: An unconfirmed draft card offers **Check status** and **Dismiss**. Clicking **Check status** runs a read-only lookup on the Hub for that draft's request key — it never re-sends the message, and still works after a reconnect. If delivery is confirmed, the card updates to **Sent**. If delivery is still not confirmed (including when no record is found, because absence of a record does not prove an in-flight message was not delivered), the card stays **Delivery unconfirmed** ("Delivery still unconfirmed. It may or may not have been sent.") and offers **Check again**.
- **Blank composer late confirmations**: If a blank-composer submission times out or disconnects into **Delivery unconfirmed**, a matching late receipt for that exact submission settles it once without resending or moving focus:
  - **Sent** (`accepted`) — "Confirmed after timeout. No resend was performed."
  - **Not sent** (`denied` or `ambiguous`) — "This message was not sent. No automatic retry was performed."
  - **Delivery unconfirmed** (`unknown` or no matching result) — stays unconfirmed; open the conversation to check whether the message arrived.
- **No restored send authority**: Once a draft leaves the `draft` state or a submission is settled or timed out, a late receipt or status-only snapshot never restores confirmation tokens, editable actions, or send authority, never reopens a dismissed card, and never overwrites a newer composer.

### Compatibility with older browsers or Hubs

Draft review is negotiated as an independent `draft` capability during session startup (`session.hello` / `session.ready`), separate from `auto_turns` (hands-free turns).

- **Older browser with an updated Hub**: If the browser does not advertise `draft` and a spoken request requires confirmation, nothing is sent and the Hub displays: *"Needs confirmation. Nothing sent. Reload the page to update Voice."* Reload the page to load the updated Voice client.
- **Updated browser with an older Hub**: If the Hub does not grant `draft`, the Voice page displays: *"Draft review isn't available here. Spoken requests may send immediately."* Sending from the blank composer is unavailable until the Hub is updated.

## When the microphone stops by itself

The microphone is turned off, with a visible reason, and you start it again with a click or keypress. It never resumes on its own.

- **Tab hidden.** Leaving the tab stops capture immediately. Speech you had not finished is discarded; requests already submitted still complete. Spoken replies are held while you are away.
- **Silence.** After about 5 minutes without speech.
- **Connection lost.** If the voice connection drops or audio cannot be sent fast enough.
- **Message too long.** At 90 seconds of continuous speech you see "Long message — finish to send; recording stops at 1:50". At 1:50 the recording stops and the turn is **not sent**. Voice Mode never sends or splits a long message automatically.

## Tips and limits

- Use headphones. Speaker output picked up by the microphone can be mistaken for speech; Voice Mode raises its threshold while it is speaking, but this is not a guarantee.
- Short noises (a cough or a click) are discarded locally.
- Turn boundaries are decided in your browser from sound level, not from what you say. A long pause mid-sentence can end a turn early.
- If the connection is lost with sends in flight, they are shown as **Delivery unconfirmed** and are never re-sent automatically.
