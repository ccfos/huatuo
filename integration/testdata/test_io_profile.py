#!/usr/bin/env python3
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

"""Generate controlled file calls; the Shell test owns all result assertions.

The parent gates activity through pipes so imports, setup and diagnostic output
cannot contribute regular-file IO during the measured interval.
"""

import ctypes
import errno
import json
import mmap
import os
import resource
import signal
import sys
import time
from concurrent.futures import ThreadPoolExecutor


BLOCK_SIZE = 4096
READ_SIZE = 2048
FILE_SIZE = 2 * BLOCK_SIZE
TAIL_SIZE = 17
clock_ns = getattr(time, "monotonic_ns", lambda: int(time.monotonic() * 1000000000))
wall_clock_ns = getattr(time, "time_ns", lambda: int(time.time() * 1000000000))


def run(fd, iterations, alternate=None):
    results = {direction: {} for direction in ("read", "write")}
    short_calls = {"read": 0, "write": 0}
    error_numbers = {}

    def record(direction, requested, operation):
        try:
            returned = operation()
            size = len(returned) if isinstance(returned, bytes) else returned
            if size > 0:
                outcome = "success"
                if size < requested:
                    short_calls[direction] += 1
            elif requested == 0:
                outcome = "zero_length"
            elif direction == "read":
                outcome = "eof"
            else:
                outcome = "zero_result"
        except OSError as error:
            outcome, size = "error", 0
            key = str(error.errno)
            error_numbers[key] = error_numbers.get(key, 0) + 1
        counters = results[direction].setdefault(outcome, {"bytes": 0, "count": 0})
        counters["bytes"] += size
        counters["count"] += 1

    # Truncation is outside the selected read_iter/write_iter boundaries.
    os.ftruncate(fd, FILE_SIZE)
    data = b"x" * BLOCK_SIZE
    started = clock_ns()
    def write():
        os.lseek(fd, 0, os.SEEK_SET)
        return os.write(fd, data)

    for i in range(iterations):
        if alternate is None or i != alternate:
            record("write", BLOCK_SIZE, lambda: os.pwrite(fd, data, 0))
        else:
            record("write", BLOCK_SIZE, write)
    # Put a distinct EOF call site on a refresh boundary in the count case.
    eof_index = alternate if alternate is not None and alternate >= 0 else iterations // 2
    for i in range(iterations // 2 + 1):
        if i == eof_index:
            os.lseek(fd, FILE_SIZE, os.SEEK_SET)
            record("read", BLOCK_SIZE, lambda: os.read(fd, BLOCK_SIZE))
        else:
            record("read", READ_SIZE, lambda: os.pread(fd, READ_SIZE, 0))
    record("read", BLOCK_SIZE, lambda: os.pread(fd, BLOCK_SIZE, FILE_SIZE - TAIL_SIZE))
    record("read", 0, lambda: os.pread(fd, 0, 0))
    record("write", 0, lambda: os.pwrite(fd, b"", 0))
    # generic_write_checks runs inside ext4/XFS write_iter: first a short
    # write reaches RLIMIT_FSIZE, then the next write returns EFBIG there.
    record("write", BLOCK_SIZE, lambda: os.pwrite(fd, data, FILE_SIZE))
    record("write", BLOCK_SIZE, lambda: os.pwrite(fd, data, FILE_SIZE + TAIL_SIZE))
    finished = clock_ns()
    return {
        "started_ns": started,
        "finished_ns": finished,
        "results": results,
        "read_size": READ_SIZE,
        "short_calls": short_calls,
        "error_numbers": error_numbers,
        "elapsed_ns": finished - started,
        "file_size": os.fstat(fd).st_size,
    }


def set_comm(libc, name):
    if libc.prctl(15, ctypes.c_char_p(name.encode()), 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), "PR_SET_NAME")


def time_phase(fd, libc, phase):
    # Distinct system call sites yield distinct stack IDs even without symbols.
    name = "io-phase-%d" % phase
    set_comm(libc, name)
    # Each phase writes once. Its byte count identifies every frame of that stack.
    data = b"x" * (BLOCK_SIZE - phase)
    os.lseek(fd, 0, os.SEEK_SET)
    write = (
        lambda: os.pwrite(fd, data, 0),
        lambda: os.write(fd, data),
        lambda: os.writev(fd, [data]),
        lambda: os.write(fd, data),
    )[phase]
    started = clock_ns()
    written = write()
    finished = clock_ns()
    read = len(os.pread(fd, READ_SIZE, 0))
    return {
        "comm": name,
        "started_ns": started,
        "finished_ns": finished,
        "results": {
            "write": {"success": {"bytes": written, "count": 1}},
            "read": {"success": {"bytes": read, "count": 1}},
        },
    }


def thread_writes(fd, libc, worker):
    # The two writers share a process name and CPU. Move the first writer
    # before its second call so only a thread-local sample follows it.
    cpus = os.sched_getaffinity(0)
    os.sched_setaffinity(0, {min(cpus)})
    set_comm(libc, "io-worker")
    first = os.pwrite(fd, b"a" * 1024, 0)

    def write():
        set_comm(libc, "io-worker")
        return os.write(fd, b"b" * 2048)

    peer = worker.submit(write).result()
    os.sched_setaffinity(0, {max(cpus)})
    last = os.writev(fd, [b"c" * 4096])
    return {
        "writes": [first, peer, last],
        "results": {
            "write": {"success": {"bytes": first + peer + last, "count": 3}},
            "read": {"success": {"bytes": len(os.pread(fd, READ_SIZE, 0)), "count": 1}},
        },
    }


def overflow(fd, keys):
    libc = ctypes.CDLL(None, use_errno=True)
    data = b"x" * 19
    total = 0
    started = wall_clock_ns()
    for i in range(keys):
        set_comm(libc, "io-%d" % i)
        total += os.pwrite(fd, data, 0)
    zero_bytes = os.pwrite(fd, b"", 0)
    # A failed write needs no aggregation key, even after the table fills.
    try:
        os.pwrite(fd, data, FILE_SIZE + TAIL_SIZE)
    except OSError as error:
        if error.errno != errno.EFBIG:
            raise
    else:
        raise AssertionError("write beyond RLIMIT_FSIZE unexpectedly succeeded")
    finished = wall_clock_ns()
    return {
        "bytes": total,
        "count": keys,
        "zero_bytes": zero_bytes,
        "started_ns": started,
        "finished_ns": finished,
    }


def erofs_write(source_path, target_path):
    # Keep the mapped page cold until the outer write faults it in.
    with open(source_path, "rb") as source, open(target_path, "xb", buffering=0) as target:
        with mmap.mmap(source.fileno(), BLOCK_SIZE, access=mmap.ACCESS_READ) as data:
            if hasattr(data, "madvise"):
                data.madvise(mmap.MADV_RANDOM)
            print("ready", flush=True)
            if sys.stdin.readline() != "write\n":
                sys.exit(1)
            print(os.write(target.fileno(), data), flush=True)
            sys.stdin.readline()


def main():
    if sys.argv[2:3] == ["erofs-write"]:
        erofs_write(sys.argv[3], sys.argv[1])
        return

    # Keep the peer alive until stop. On glibc 2.31 thread exit can load
    # libgcc_s.so.1 and add unrelated reads to the measured process.
    worker = ThreadPoolExecutor(max_workers=1)
    fd = os.open(sys.argv[1], os.O_CREAT | os.O_TRUNC | os.O_RDWR, 0o600)
    try:
        if sys.argv[2:] == ["stream"]:
            data = b"x" * (128 * 1024)
            while True:
                os.pwrite(fd, data, 0)
                os.pread(fd, READ_SIZE, 0)
                time.sleep(0.005)

        os.pwrite(fd, b"s" * FILE_SIZE, 0)
        blocker = None
        if sys.argv[2:]:
            blocker = ctypes.CDLL(sys.argv[2])
            status = blocker.io_profile_fault_support()
            if status != 0:
                print("io-cutoff-unavailable {}".format(-status), flush=True)
                blocker = None
        libc = ctypes.CDLL(None, use_errno=True)
        signal.signal(signal.SIGXFSZ, signal.SIG_IGN)
        _, hard_limit = resource.getrlimit(resource.RLIMIT_FSIZE)
        resource.setrlimit(resource.RLIMIT_FSIZE, (FILE_SIZE + TAIL_SIZE, hard_limit))
        print("io-workload-ready", flush=True)
        for command in sys.stdin:
            fields = command.split()
            if fields == ["stop"]:
                return
            if fields == ["thread-writes"]:
                print(json.dumps(thread_writes(fd, libc, worker)), flush=True)
                continue
            if len(fields) == 2 and fields[0] == "wait":
                time.sleep(max(0, (int(fields[1]) - clock_ns()) / 1000000000))
                print("io-wait-complete", flush=True)
                continue
            if fields == ["blocked-read"]:
                if blocker is None:
                    raise ValueError("blocked-read requires userfaultfd")
                size = blocker.io_profile_blocked_read(fd)
                if size < 0:
                    raise OSError(-size, os.strerror(-size))
                print(json.dumps({"bytes": size, "finished_ns": wall_clock_ns()}), flush=True)
                continue
            if len(fields) == 2 and fields[0] == "time-phase":
                print(json.dumps(time_phase(fd, libc, int(fields[1]))), flush=True)
                continue
            if len(fields) == 2 and fields[0] == "overflow":
                print(json.dumps(overflow(fd, int(fields[1]))), flush=True)
                continue
            if len(fields) not in (2, 3) or fields[0] != "run":
                raise ValueError("expected run <iterations> [alternate write index] or stop")
            alternate = int(fields[2]) if len(fields) == 3 else None
            print(json.dumps(run(fd, int(fields[1]), alternate)), flush=True)
    finally:
        worker.shutdown()
        os.close(fd)


if __name__ == "__main__":
    main()
