# Embedded speech assets

This directory holds no verbal speech. Spoken receipts, refusals and
confirmations are produced only by the selected speech provider; when it cannot
speak, the outcome is shown as text with a display-only "Audio unavailable."
status.

`bottle_decay_24k.pcm` — raw mono PCM16 little-endian, 24 kHz, 32,640 samples
(1.36 s, 65,280 bytes = 68 x 20 ms frames): the soft non-verbal "blown bottle"
cue played when delayed speech is unavailable. It is deterministic output of
`bottle_decay.py` (seeded noise, no inputs), which writes a 44-byte-header WAV;
strip the header to get the PCM:

    python3 -I bottle_decay.py && tail -c +45 bottle-1360ms.wav > bottle_decay_24k.pcm
