---
title: Voice Mode Hands-Free Turns (Experimental)
description: Keep the microphone open in Voice Mode and let Scion end each message when you pause.
---

By default, Voice Mode sends one message per microphone activation: you hold to talk (press-to-talk) or press to start and press again to stop and send (press-to-toggle). **Hands-free turn detection** is an opt-in experiment for press-to-toggle. You press the microphone once, keep talking in natural sentences, and Voice Mode ends each message when you pause. The microphone stays open for your next request.

:::caution
Hands-free turn detection is experimental and **off by default**. It is controlled by the `hub.voice_auto_turn_detection` experiment (which requires `hub.voice_mode`) and your own preference. See [Experiments](/scion/reference/experiments/).
:::

## Turn it on

1. A Hub admin enables `hub.voice_auto_turn_detection` (and `hub.voice_mode`).
2. Open **Profile → Microphone / Voice**, set the activation mode to **Press-to-toggle**, and switch on **End my turn automatically when I pause**. The switch only appears while the experiment is on. Save your preferences.

Saving preferences never opens the microphone. Hands-free mode applies only to press-to-toggle; press-to-talk and hotword mode are unchanged. If the experiment is off, or the Hub does not grant the capability for a session, Voice Mode behaves as a normal press-to-toggle.

## What you see

While hands-free is active, the toolbar microphone shows a short status next to it:

| Status | Meaning |
| :--- | :--- |
| **Listening for speech** | The microphone is open and waiting for you to speak. On the Voice page the status pill shows the same words (in green, not the orange "On device" of a single manual message). |
| **Hearing you** | You are speaking; a pause of about 1.2 seconds ends the message. |
| **Processing** | A message was sent and its result has not arrived yet. The microphone stays open, so you can keep talking. |

There is one control, the microphone button. It does not grow extra buttons:

- **Click the microphone (or press Space)** to finish. If you are mid-sentence, what you have said is sent once and the microphone turns off. If you are between messages, the microphone simply turns off and nothing extra is sent. If Voice Mode has just ended a message for you at the same moment, it is still sent only once.
- **Escape** discards what you are saying and turns the microphone off.

Nothing keeps recording after either. Messages that were already sent are not affected by either.

Screen readers announce when listening starts, when a request is processing and finished, long-message warnings, and when the microphone stops and why.

## When the microphone stops by itself

The microphone is turned off, with a visible reason, and you start it again with a click or keypress. It never resumes on its own.

- **Tab hidden.** Leaving the tab stops capture immediately. Speech you had not finished is discarded; messages already sent still complete. Spoken replies are held while you are away.
- **Silence.** After about 5 minutes without speech.
- **Connection lost.** If the voice connection drops or audio cannot be sent fast enough.
- **Message too long.** At 90 seconds of continuous speech you see "Long message — finish to send; recording stops at 1:50". At 1:50 the recording stops and the message is **not sent**. Voice Mode never sends or splits a long message automatically.

## Tips and limits

- Use headphones. Speaker output picked up by the microphone can be mistaken for speech; Voice Mode raises its threshold while it is speaking, but this is not a guarantee.
- Short noises (a cough or a click) are discarded locally.
- Turn boundaries are decided in your browser from sound level, not from what you say. A long pause mid-sentence can end a message early.
- If the connection is lost with messages in flight, they are shown as unconfirmed and are never re-sent automatically.
