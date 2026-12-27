# Embedded speech assets

`okay_i_sent_it_24k.pcm` — raw mono PCM16 little-endian, 24 kHz, ~1.24 s
(59,570 bytes), speaking "Okay, I sent it". Used as the Hub-local spoken
fallback for a verified accepted send whose provider confirmation was
suppressed.

`i_didnt_send_that_24k.pcm` — raw mono PCM16 little-endian, 24 kHz, ~1.02 s
(48,820 bytes), speaking "I didn't send that.". Used as the Hub-local spoken
fallback when a denied receipt's non-canonical provider speech is suppressed.

`which_agent_or_project_did_you_mean_24k.pcm` — raw mono PCM16 little-endian,
24 kHz, ~2.20 s (105,638 bytes), speaking "Which agent or project did you mean?".
Used as the Hub-local spoken fallback when an ambiguous receipt's non-canonical
provider speech is suppressed.

`delivery_status_is_unconfirmed_24k.pcm` — raw mono PCM16 little-endian, 24 kHz,
~2.02 s (97,138 bytes), speaking "Delivery status is unconfirmed.". Used as the
Hub-local spoken fallback when an unknown receipt's non-canonical provider
speech is suppressed.

`cant_verify_spoken_sends_24k.pcm` (~4.1 s, 197,558 bytes) speaks "I can't verify
spoken sends in this session. I didn't send anything." and
`couldnt_read_back_24k.pcm` (~4.6 s, 219,652 bytes) speaks "I couldn't read that
back reliably, so I didn't send anything. Please ask again." They are the
Hub-local audio for those two fixed spoken-send refusals (exact text, matching
caption, no provider call). Both were generated with the same flite command
below, using `textfile=` for the apostrophes.

Generated offline with FFmpeg 7.1's `flite` source (CMU Flite, `slt` voice;
BSD-style license, output carries no restriction), silence-trimmed and
loudness-normalized (use `textfile=` when the text contains an apostrophe):

    ffmpeg -f lavfi -i "flite=text='Okay, I sent it':voice=slt" \
      -af "silenceremove=start_periods=1:start_threshold=-50dB,areverse,silenceremove=start_periods=1:start_threshold=-50dB,areverse,loudnorm=I=-20:TP=-2" \
      -ar 24000 -ac 1 -f s16le okay_i_sent_it_24k.pcm

    printf "I didn't send that." > /tmp/denied.txt && \
    ffmpeg -f lavfi -i "flite=textfile=/tmp/denied.txt:voice=slt" \
      -af "silenceremove=start_periods=1:start_threshold=-50dB,areverse,silenceremove=start_periods=1:start_threshold=-50dB,areverse,loudnorm=I=-20:TP=-2" \
      -ar 24000 -ac 1 -f s16le i_didnt_send_that_24k.pcm

    ffmpeg -f lavfi -i "flite=text='Which agent or project did you mean?':voice=slt" \
      -af "silenceremove=start_periods=1:start_threshold=-50dB,areverse,silenceremove=start_periods=1:start_threshold=-50dB,areverse,loudnorm=I=-20:TP=-2" \
      -ar 24000 -ac 1 -f s16le which_agent_or_project_did_you_mean_24k.pcm

    ffmpeg -f lavfi -i "flite=text='Delivery status is unconfirmed.':voice=slt" \
      -af "silenceremove=start_periods=1:start_threshold=-50dB,areverse,silenceremove=start_periods=1:start_threshold=-50dB,areverse,loudnorm=I=-20:TP=-2" \
      -ar 24000 -ac 1 -f s16le delivery_status_is_unconfirmed_24k.pcm

`bottle_decay_24k.pcm` — raw mono PCM16 little-endian, 24 kHz, 32,640 samples
(1.36 s, 65,280 bytes = 68 x 20 ms frames): the soft non-verbal "blown bottle"
cue played when delayed speech is unavailable. It is deterministic output of
`bottle_decay.py` (seeded noise, no inputs), which writes a 44-byte-header WAV;
strip the header to get the PCM:

    python3 -I bottle_decay.py && tail -c +45 bottle-1360ms.wav > bottle_decay_24k.pcm

`cant_repeat_reliably_24k.pcm` — raw mono PCM16 little-endian, 24 kHz, speaking
"I can't repeat that reliably.". Used as the Hub-local spoken recovery when a
recall turn's unverified fallback (or its clarification) cannot be spoken
through verified provider synthesis. Generated with the same flite command as
above, using `textfile=` for the apostrophe:

    printf "I can't repeat that reliably." > /tmp/rr.txt && \
    ffmpeg -f lavfi -i "flite=textfile=/tmp/rr.txt:voice=slt" \
      -af "silenceremove=start_periods=1:start_threshold=-50dB,areverse,silenceremove=start_periods=1:start_threshold=-50dB,areverse,loudnorm=I=-20:TP=-2" \
      -ar 24000 -ac 1 -f s16le cant_repeat_reliably_24k.pcm
