#!/usr/bin/env python3
"""Generates the test .torrent files and prints the expected hashes.

Usage (from internal/torrent/testdata): python3 gen.py

The hashes are computed here, independently of the Go code, with hashlib, over the
raw bytes of the `info` dict as written in the file. The constants in
torrent_test.go must match the output of this script.
No network access; the files are deterministic.
"""
import hashlib
import os


def benc(v):
    if isinstance(v, int):
        return b"i%de" % v
    if isinstance(v, bytes):
        return b"%d:%s" % (len(v), v)
    if isinstance(v, str):
        return benc(v.encode())
    if isinstance(v, list):
        return b"l" + b"".join(benc(x) for x in v) + b"e"
    if isinstance(v, dict):
        return b"d" + b"".join(benc(k) + benc(v[k]) for k in sorted(v)) + b"e"
    raise TypeError(v)


def torrent(info_raw, extra):
    """Assembles the file: the raw bytes of info are inserted as is."""
    d = dict(extra)
    parts = [(b"info", info_raw)]
    body = b"".join(benc(k) + v for k, v in sorted([(k.encode(), benc(v)) for k, v in d.items()] + parts))
    return b"d" + body + b"e"


PIECES = bytes(range(20)) * 2  # 2 fake SHA-1 pieces (40 bytes)
out = {}

# v1 single-file, announce only
info1 = benc({"length": 32768, "name": "mono.bin", "piece length": 16384, "pieces": PIECES})
out["v1.torrent"] = (info1, torrent(info1, {"announce": "http://tracker.example/announce", "comment": "v1"}))

# v1 multi-file with padding file + announce-list in 3 tiers (duplicate and schemes to filter)
info_multi = benc({
    "files": [
        {"length": 10000, "path": ["dir", "a.bin"]},
        {"attr": "p", "length": 6384, "path": [".pad", "6384"]},
        {"length": 16384, "path": ["b.bin"]},
    ],
    "name": "multi",
    "piece length": 16384,
    "pieces": PIECES,
    "private": 1,
})
out["multi.torrent"] = (info_multi, torrent(info_multi, {
    "announce": "http://t1.example/announce",
    "announce-list": [
        ["http://t1.example/announce", "udp://t2.example:6969/announce"],
        ["ftp://ignored.example/x", "http://t1.example/announce"],
        ["https://t3.example/announce"],
        ["wss://ignored.example/"],
    ],
}))

# v1 with UNSORTED info keys: the hash must cover the raw bytes.
info_unsorted = (b"d" + benc("pieces") + benc(PIECES) + benc("name") + benc("unsorted.bin")
                 + benc("length") + benc(100) + benc("piece length") + benc(16384) + b"e")
out["unsorted.torrent"] = (info_unsorted, torrent(info_unsorted, {"announce": "udp://t.example:80/announce"}))

# Hybrid (BEP 52): pieces + file tree + meta version 2
ROOT = hashlib.sha256(b"root").digest()
info_hybrid = benc({
    "file tree": {"hybrid.bin": {"": {"length": 32768, "pieces root": ROOT}}},
    "length": 32768,
    "meta version": 2,
    "name": "hybrid.bin",
    "piece length": 16384,
    "pieces": PIECES,
})
out["hybrid.torrent"] = (info_hybrid, torrent(info_hybrid, {"announce": "http://h.example/announce"}))

# pure v2: no `pieces`, size = sum of the file tree
info_v2 = benc({
    "file tree": {
        "d": {"x.bin": {"": {"length": 20000, "pieces root": ROOT}}},
        "y.bin": {"": {"length": 5000, "pieces root": ROOT}},
    },
    "meta version": 2,
    "name": "v2dir",
    "piece length": 16384,
})
out["v2.torrent"] = (info_v2, torrent(info_v2, {"announce": "http://v2.example/announce"}))

here = os.path.dirname(os.path.abspath(__file__))
for name, (info, data) in out.items():
    with open(os.path.join(here, name), "wb") as f:
        f.write(data)
    assert info in data  # raw bytes present as is
    print("%-18s sha1=%s sha256=%s" % (name, hashlib.sha1(info).hexdigest(), hashlib.sha256(info).hexdigest()))
