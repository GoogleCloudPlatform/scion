#!/usr/bin/env python3
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Reads one RFB framebuffer from 127.0.0.1:5900 in the current network namespace.
# Usage: desktop-rfb-capture.py R G B before|after

import socket, struct, sys

def rd(s, n):
    b = b""
    while len(b) < n:
        c = s.recv(n - len(b))
        if not c:
            raise SystemExit("rfb: connection closed")
        b += c
    return b

def capture():
    s = socket.create_connection(("127.0.0.1", 5900), timeout=15)
    rd(s, 12)
    s.sendall(b"RFB 003.008\n")
    n = rd(s, 1)[0]
    types = rd(s, n)
    if 1 not in types:
        raise SystemExit("rfb: no None security type offered: %r" % list(types))
    s.sendall(b"\x01")
    if struct.unpack(">I", rd(s, 4))[0] != 0:
        raise SystemExit("rfb: security failed")
    s.sendall(b"\x01")
    w, h = struct.unpack(">HH", rd(s, 4))
    rd(s, 16)
    rd(s, struct.unpack(">I", rd(s, 4))[0])
    # 32bpp true colour, little endian, R<<16 G<<8 B.
    s.sendall(struct.pack(">BxxxBBBBHHHBBBxxx", 0, 32, 24, 0, 1, 255, 255, 255, 16, 8, 0))
    s.sendall(struct.pack(">BxHi", 2, 1, 0))
    s.sendall(struct.pack(">BBHHHH", 3, 0, 0, 0, w, h))
    fb = bytearray(w * h * 4)
    got = 0
    while got < w * h:
        t = rd(s, 1)[0]
        if t != 0:
            raise SystemExit("rfb: unexpected server message %d" % t)
        rd(s, 1)
        for _ in range(struct.unpack(">H", rd(s, 2))[0]):
            x, y, rw, rh, enc = struct.unpack(">HHHHi", rd(s, 12))
            if enc != 0:
                raise SystemExit("rfb: unexpected encoding %d" % enc)
            data = rd(s, rw * rh * 4)
            for row in range(rh):
                o = ((y + row) * w + x) * 4
                fb[o:o + rw * 4] = data[row * rw * 4:(row + 1) * rw * 4]
            got += rw * rh
    return w, h, fb

def count(fb, rgb):
    r, g, b = rgb
    return bytes(fb).count(bytes([b, g, r, 0])) + bytes(fb).count(bytes([b, g, r, 255]))

if __name__ == "__main__":
    marker = tuple(int(v) for v in sys.argv[1:4])
    phase = sys.argv[4]
    w, h, fb = capture()
    colours = len({bytes(fb[i:i + 4]) for i in range(0, len(fb), 4)})
    n = count(fb, marker)
    print("frame %dx%d distinct_colours=%d marker_pixels=%d" % (w, h, colours, n))
    if w <= 0 or h <= 0 or colours < 1:
        raise SystemExit("empty framebuffer")
    if phase == "before" and n != 0:
        raise SystemExit("marker colour already present before launch")
    if phase == "after" and n < 1000:
        raise SystemExit("marker not rendered in framebuffer")
