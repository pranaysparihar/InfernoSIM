"""Redis recovery controls for scripts/redis-smoke.sh's disposable server."""

import json
import os
from pathlib import Path
import socket
import sqlite3
import sys
import time
from contextlib import closing, contextmanager


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


class Disconnected(ConnectionError):
    """The server closed the connection before returning a reply."""


class Redis:
    """The lab needs only scalar RESP2 replies and one deliberately unread reply."""

    def __init__(self, sock):
        self.sock = sock
        self.reader = sock.makefile("rb")

    def send(self, *args):
        parts = [str(arg).encode("ascii") for arg in args]
        data = [b"*%d\r\n" % len(parts)]
        for part in parts:
            data.extend((b"$%d\r\n" % len(part), part, b"\r\n"))
        self.sock.sendall(b"".join(data))

    def reply(self):
        try:
            line = self.reader.readline(4096)
        except ConnectionResetError as exc:
            raise Disconnected() from exc
        if not line:
            raise Disconnected()
        require(line.endswith(b"\r\n"), "incomplete Redis reply")
        kind, value = line[:1], line[1:-2]
        if kind == b"+":
            return value.decode("ascii")
        if kind == b":":
            return int(value)
        if kind == b"$":
            size = int(value)
            if size == -1:
                return None
            require(0 <= size <= 65536, "invalid Redis bulk length")
            payload = self.reader.read(size + 2)
            require(len(payload) == size + 2 and payload.endswith(b"\r\n"), "short Redis bulk reply")
            return payload[:-2].decode("ascii")
        raise RuntimeError("Redis command failed or returned a non-scalar reply")

    def command(self, *args):
        self.send(*args)
        return self.reply()

    def stat(self, section, name):
        lines = self.command("INFO", section).splitlines()
        return next(line.split(":", 1)[1] for line in lines if line.startswith(name + ":"))


@contextmanager
def connect(port):
    with socket.create_connection(("127.0.0.1", port), timeout=3) as sock:
        client = Redis(sock)
        with closing(client.reader):
            require(client.command("AUTH", os.environ["REDIS_LAB_PASSWORD"]) == "OK", "authentication failed")
            yield client


def ready(port):
    deadline = time.monotonic() + 20
    while True:
        try:
            with connect(port) as client:
                require(client.command("PING") == "PONG" and client.command("DBSIZE") == 0,
                        "expected an empty Redis instance")
                return client.stat("server", "redis_version")
        except (ConnectionError, TimeoutError):
            if time.monotonic() >= deadline:
                raise RuntimeError("Redis did not become ready")
            time.sleep(0.1)


# Separate transactions model writes to a durable destination. A safe recipient
# rejects an old fencing token or a retry of the same business ID (token zero).
def refund(path, safe, fence=0):
    with closing(sqlite3.connect(path)) as db, db:
        db.execute("""
            INSERT INTO effects (refund_id, cents, fence)
            SELECT 'refund-1', 1250, ?
            WHERE ? OR NOT EXISTS (
                SELECT 1 FROM effects WHERE refund_id='refund-1' AND fence >= ?
            )""", (fence, not safe, fence))


def observe(path):
    with closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)) as db:
        rows = db.execute("SELECT refund_id, cents, fence FROM effects ORDER BY rowid").fetchall()
    require(all(row[:2] == ("refund-1", 1250) for row in rows), "unexpected destination write")
    return [row[2] for row in rows]


# Redis allocates a monotonically increasing token in the same operation that
# grants the lease. The destination has to enforce it after a paused holder wakes.
ACQUIRE = """
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
local token = redis.call('INCR', KEYS[2])
redis.call('SET', KEYS[1], token, 'PX', ARGV[1])
return token
"""


def lease(first, second, key, path, safe, inject):
    counter = key + ":fence"
    old = first.command("EVAL", ACQUIRE, 2, key, counter, 150 if inject else 60000)
    require(old == 1, "first worker missed the lease")
    if inject:
        deadline = time.monotonic() + 5
        while second.command("PTTL", key) != -2:
            require(time.monotonic() < deadline, "lease did not expire")
            time.sleep(0.01)
    new = second.command("EVAL", ACQUIRE, 2, key, counter, 60000)
    require(new == (2 if inject else 0), "unexpected lease transfer")
    if new:
        refund(path, safe, new)
    refund(path, safe, old)
    require(second.command("GET", key) == str(new or old), "active lease lost")
    second.command("DEL", key, counter)
    return {"first_token": old, "second_token": new}


def evict(client, key):
    # This is the only volatile key in the disposable server. Apply genuine
    # maxmemory pressure and require a Redis eviction, not an expiry or DEL.
    before = int(client.stat("stats", "evicted_keys"))
    require(client.command("PTTL", key) > 0, "marker missing before pressure")
    require(client.command("CONFIG", "SET", "maxmemory", 1) == "OK", "memory limit not applied")
    try:
        client.command("PING")
    finally:
        require(client.command("CONFIG", "SET", "maxmemory", 0) == "OK", "memory limit not restored")
    delta = int(client.stat("stats", "evicted_keys")) - before
    require(delta == 1 and client.command("GET", key) is None, "marker not evicted")
    return delta


def cache(writer, reader, key, path, safe, inject, case):
    writer.command("SET", key, "pending")
    delayed_fill = reader.command("GET", key)
    require(delayed_fill == "pending", "missing pending cache state")
    refund(path, safe)
    require(writer.command("SET", key, "done", "EX", 120) == "OK", "marker not written")
    require(reader.command("GET", key) == "done", "commit marker was not visible")
    evictions = 0
    expected = "done"
    if inject and case == "stale-cache":
        reader.command("SET", key, delayed_fill)
        expected = "pending"
    elif inject:
        evictions = evict(reader, key)
        expected = None
    seen = reader.command("GET", key)
    require(seen == expected, "cache fault not exercised")
    if seen != "done":
        refund(path, safe)
    reader.command("DEL", key)
    return {"cache_value": seen, "evicted_keys_delta": evictions}


def lost_reply(writer, peer, key, path, safe, inject, port):
    refund(path, safe)
    ack = None
    recovered = None
    disconnected = False
    if inject:
        # Suppress only the marker acknowledgement. Prove SET took effect
        # through a second connection before disconnecting the original writer.
        writer_id = writer.command("CLIENT", "ID")
        writer.send("CLIENT", "REPLY", "SKIP")
        writer.send("SET", key, "done")
        deadline = time.monotonic() + 3
        while peer.command("GET", key) != "done":
            require(time.monotonic() < deadline, "marker not committed")
            time.sleep(0.01)
        require(peer.command("CLIENT", "KILL", "ID", writer_id) == 1, "disconnect missed")
        try:
            writer.reply()
        except Disconnected:
            disconnected = True
        else:
            raise RuntimeError("writer received the suppressed acknowledgement")
        with connect(port) as replacement:
            if safe:
                recovered = replacement.command("GET", key)
                require(recovered == "done", "reconciliation failed")
            else:
                refund(path, safe)
                require(replacement.command("SET", key, "done") == "OK", "marker retry failed")
    else:
        ack = writer.command("SET", key, "done")
        require(ack == "OK", "missing baseline reply")
    require(peer.command("GET", key) == "done", "marker absent after recovery")
    peer.command("DEL", key)
    return {"ack": ack, "disconnected": disconnected, "recovered_marker": recovered}


def trial(port, out, case, safe, inject):
    mode = "safe" if safe else "unsafe"
    key = f"{case}-{mode}-{'fault' if inject else 'baseline'}"
    path = out / (key + ".sqlite")
    with closing(sqlite3.connect(path)) as db:
        db.execute("CREATE TABLE effects (refund_id TEXT NOT NULL, cents INTEGER NOT NULL, fence INTEGER NOT NULL)")
    with connect(port) as first, connect(port) as second:
        if case == "lease-expiry":
            evidence = lease(first, second, key, path, safe, inject)
        elif case == "connection-loss":
            evidence = lost_reply(first, second, key, path, safe, inject, port)
        else:
            evidence = cache(first, second, key, path, safe, inject, case)
    fences = observe(path)
    if case == "lease-expiry":
        expected = [1] if not inject else ([2] if safe else [2, 1])
    else:
        expected = [0, 0] if inject and not safe else [0]
    require(fences == expected, f"{key}: expected destination tokens {expected}, observed {fences}")
    return {
        "mode": mode, "fault": inject, "observations": evidence,
        "destination": path.name, "effects": len(fences), "fences": fences,
        "verdict": "duplicate_refund" if len(fences) > 1 else "passed",
    }


def main(port, out, image):
    result = {"version": 1, "redis_version": ready(port), "image": image, "cases": []}
    for case in ("lease-expiry", "stale-cache", "eviction", "connection-loss"):
        runs = [trial(port, out, case, safe, inject)
                for inject in (False, True) for safe in (True, False)]
        result["cases"].append({"id": case, "status": "passed", "runs": runs})
    result["status"] = "passed"
    with (out / "redis.json").open("x") as report:
        json.dump(result, report, indent=2)
        report.write("\n")


if __name__ == "__main__":
    main(int(sys.argv[1]), Path(sys.argv[2]), sys.argv[3])
