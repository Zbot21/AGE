#!/usr/bin/env python3
"""Independent implementation of the Section 2.2 canonical encoding and hash,
with the caused_by and salience fields of Tab 2 Section 4.3.

Regenerate the vectors with: python3 golden.py > golden.json
It shares no code with the Go implementation, so the two check each other.
"""
import hashlib
import json
import struct


def sha(b): return hashlib.sha256(b).digest()
def u32(n): return struct.pack(">I", n)
def u64(n): return struct.pack(">Q", n)
def s(x): return u32(len(x.encode())) + x.encode()
def strs(xs): return u32(len(xs)) + b"".join(s(x) for x in xs)


def val(v):
    if v is None: return b"\x00"
    if isinstance(v, bool): return b"\x01" + (b"\x01" if v else b"\x00")
    if isinstance(v, int): return b"\x02" + struct.pack(">q", v)
    if isinstance(v, str): return b"\x03" + s(v)
    if isinstance(v, list): return b"\x04" + u32(len(v)) + b"".join(map(val, v))
    keys = sorted(v, key=lambda k: k.encode())
    return b"\x05" + u32(len(v)) + b"".join(s(k) + val(v[k]) for k in keys)


def entity(id, kind, owner, tags, props):
    return "E:" + id, b"\x10" + s(id) + s(kind) + s(owner) + strs(sorted(tags)) + val(props)

def relation(a, t, b, meta):
    return "R:%s\0%s\0%s" % (a, t, b), b"\x11" + s(a) + s(t) + s(b) + val(meta)

def actor(id, role, ent, active):
    return "A:" + id, b"\x12" + s(id) + s(role) + s(ent) + (b"\x01" if active else b"\x00")

def sched(id, due, seq, hook, target, causes, payload):
    return "S:" + id, b"\x13" + s(id) + u64(due) + u64(seq) + s(hook) + s(target) + strs(causes) + val(payload)

def engine(ss, als, es, prompts):
    ks = sorted(prompts)
    return "M:engine", b"\x14" + u64(ss) + u64(als) + u64(es) + u32(len(ks)) + b"".join(s(k) + u64(prompts[k]) for k in ks)

def event(id, typ, vis, salience, causes, payload):
    return b"\x15" + s(id) + s(typ) + strs(vis) + struct.pack(">q", salience) + strs(causes) + val(payload)


def root(records, time):
    buckets = {}
    for key, rec in records:
        k = key.encode()
        idx = struct.unpack(">I", sha(k)[:4])[0] & 0xFFFF
        buckets.setdefault(idx, []).append((k, sha(rec)))
    level = [sha(b"".join(u32(len(k)) + k + d for k, d in sorted(buckets[i]))) if i in buckets
             else sha(b"AGE_EMPTY_BUCKET_V1") for i in range(65536)]
    for _ in range(3):
        level = [sha(b"AGE_NODE_V1" + b"".join(level[i:i + 16])) for i in range(0, len(level), 16)]
    assert len(level) == 16
    return sha(b"AGE_MERKLE16_V1" + u64(time) + b"".join(level))


empty_engine = engine(0, 0, 0, {})
world = [
    entity("mon_1", "monster", "actor:p1", ["fire", "active"],
           {"hp": 9007199254740993, "name": "Zoë", "alive": True, "held": None,
            "stats": {"atk": -5, "b": [1, "two", False]}, "é": 1, "z": 2}),
    entity("mon_2", "monster", "world", [], {}),
    relation("mon_1", "rival", "mon_2", {"since": 3}),
    relation("mon_2", "rival", "mon_1", {}),
    actor("p1", "player", "mon_1", True),
    actor("p2", "player", "", False),
    sched("sch_1", 7, 1, "shell_expires", "mon_1", ["ev_4", "ev_2"], {"turns": 2}),
    engine(1, 12, 4, {"p1": 3, "p2": 2}),
]
events = [
    event("ev_1", "hit", ["public"], 25, [], {"dmg": 4}),
    event("ev_2", "secret", ["actor:p1", "role:dm"], 100, ["ev_1", "ev_0"], {}),
]
print(json.dumps({
    "records": [{"key": k, "bytes": b.hex()} for k, b in world],
    "root_no_records_time0": root([], 0).hex(),
    "root_empty_engine_time0": root([empty_engine], 0).hex(),
    "root_world_time5": root(world, 5).hex(),
    "root_world_time6": root(world, 6).hex(),
    "events_hash": sha(b"AGE_EVENTS_V1" + u32(len(events)) + b"".join(events)).hex(),
    "events_hash_empty": sha(b"AGE_EVENTS_V1" + u32(0)).hex(),
}, indent=1))
