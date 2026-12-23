# Embedded speech assets

`okay_i_sent_it_24k.pcm` — raw mono PCM16 little-endian, 24 kHz, ~1.24 s
(59,570 bytes), speaking "Okay, I sent it". Used as the Hub-local spoken
fallback for a verified accepted send whose provider confirmation was
suppressed.

Generated offline with FFmpeg 7.1's `flite` source (CMU Flite, `slt` voice;
BSD-style license, output carries no restriction), silence-trimmed and
loudness-normalized:

    ffmpeg -f lavfi -i "flite=text='Okay, I sent it':voice=slt" \
      -af "silenceremove=start_periods=1:start_threshold=-50dB,areverse,silenceremove=start_periods=1:start_threshold=-50dB,areverse,loudnorm=I=-20:TP=-2" \
      -ar 24000 -ac 1 -f s16le okay_i_sent_it_24k.pcm

`bottle_decay_24k.pcm` — raw mono PCM16 little-endian, 24 kHz, 32,640 samples
(1.36 s, 65,280 bytes = 68 x 20 ms frames): the soft non-verbal "blown bottle"
cue played when delayed speech is unavailable. It is deterministic output of
`bottle_decay.py` (seeded noise, no inputs), which writes a 44-byte-header WAV;
strip the header to get the PCM:

    python3 -I bottle_decay.py && tail -c +45 bottle-1360ms.wav > bottle_decay_24k.pcm
