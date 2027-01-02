#!/usr/bin/env python3
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

"""Report file call results for comparison with the profile in the Shell test.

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


def write_past_limit(fd, data):
    try:
        os.pwrite(fd, data, FILE_SIZE + TAIL_SIZE)
    except OSError as error:
        return errno.errorcode.get(error.errno, error.errno)
    return None


def run(fd, iterations, calls, alternate=None):
    # Truncation is outside the selected read_iter/write_iter boundaries.
    os.ftruncate(fd, FILE_SIZE)
    data = b"x" * BLOCK_SIZE
    written = 0
    for i in range(iterations):
        if i == alternate:
            os.lseek(fd, 0, os.SEEK_SET)
            size = calls.io_profile_write(fd, data, len(data))
        else:
            size = os.pwrite(fd, data, 0)
        written += size

    # Put a distinct EOF call site on a refresh boundary in the count case.
    eof_index = alternate if alternate is not None and alternate >= 0 else iterations // 2
    eof = None
    read = 0
    for i in range(iterations // 2 + 1):
        if i == eof_index:
            os.lseek(fd, FILE_SIZE, os.SEEK_SET)
            if i == alternate:
                eof = calls.io_profile_read(fd, ctypes.create_string_buffer(BLOCK_SIZE), BLOCK_SIZE)
            else:
                eof = len(os.read(fd, BLOCK_SIZE))
        else:
            read += len(os.pread(fd, READ_SIZE, 0))

    tail_read = len(os.pread(fd, BLOCK_SIZE, FILE_SIZE - TAIL_SIZE))
    zero_read = len(os.pread(fd, 0, 0))
    zero_write = os.pwrite(fd, b"", 0)
    tail_write = os.pwrite(fd, data, FILE_SIZE)
    return {
        "bytes": {"read": read + tail_read, "write": written + tail_write},
        "read_size": READ_SIZE,
        "eof": eof,
        "tail_read": tail_read,
        "tail_write": tail_write,
        "zero_read": zero_read,
        "zero_write": zero_write,
        "limit_error": write_past_limit(fd, data),
    }


def set_comm(libc, name):
    if libc.prctl(15, ctypes.c_char_p(name.encode()), 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), "PR_SET_NAME")


def time_phase(fd, libc, calls, phase):
    # Distinct system call sites yield distinct stack IDs even without symbols.
    name = "io-phase-%d" % phase
    set_comm(libc, name)
    # Each phase writes once. Its byte count identifies every frame of that stack.
    data = b"x" * (BLOCK_SIZE - phase)
    os.lseek(fd, 0, os.SEEK_SET)
    write = (
        lambda: calls.io_profile_write(fd, data, len(data)),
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
        "bytes": {"read": read, "write": written},
    }


def thread_writes(fd, libc, calls, worker):
    # The two writers share a process name and CPU. Move the first writer
    # before its second call so only a thread-local sample follows it.
    cpus = os.sched_getaffinity(0)
    os.sched_setaffinity(0, {min(cpus)})
    set_comm(libc, "io-worker")
    first_cpu = libc.sched_getcpu()
    first = calls.io_profile_write(fd, b"a" * 1024, 1024)

    def write():
        set_comm(libc, "io-worker")
        return libc.sched_getcpu(), os.write(fd, b"b" * 2048)

    peer_cpu, peer = worker.submit(write).result()
    os.sched_setaffinity(0, {max(cpus)})
    last_cpu = libc.sched_getcpu()
    last = os.writev(fd, [b"c" * 4096])
    return {
        "available_cpus": len(cpus),
        "write_cpus": [first_cpu, peer_cpu, last_cpu],
        "writes": [first, peer, last],
        "bytes": {
            "read": len(os.pread(fd, READ_SIZE, 0)),
            "write": first + peer + last,
        },
    }


def overflow(fd, keys):
    libc = ctypes.CDLL(None, use_errno=True)
    data = b"x" * 19
    total = 0
    for i in range(keys):
        set_comm(libc, "io-%d" % i)
        total += os.pwrite(fd, data, 0)
    zero_bytes = os.pwrite(fd, b"", 0)
    return {
        "bytes": total,
        "count": keys,
        "zero_bytes": zero_bytes,
        "limit_error": write_past_limit(fd, data),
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
        calls = None
        if sys.argv[2:3] == ["syscalls"]:
            calls = ctypes.CDLL(sys.argv[3])
        elif sys.argv[2:]:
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
                print(json.dumps(thread_writes(fd, libc, calls, worker)), flush=True)
                continue
            if fields == ["time-phases"]:
                first = time_phase(fd, libc, calls, 0)
                print(json.dumps(first), flush=True)
                for phase, offset_ms in enumerate((150, 600, 1200), 1):
                    deadline = first["finished_ns"] + offset_ms * 1000000
                    time.sleep(max(0, deadline - clock_ns()) / 1000000000)
                    print(json.dumps(time_phase(fd, libc, calls, phase)), flush=True)
                continue
            if fields == ["blocked-read"]:
                if blocker is None:
                    raise ValueError("blocked-read requires userfaultfd")
                size = blocker.io_profile_blocked_read(fd)
                if size < 0:
                    raise OSError(-size, os.strerror(-size))
                print(json.dumps({"bytes": size}), flush=True)
                continue
            if len(fields) == 2 and fields[0] == "overflow":
                print(json.dumps(overflow(fd, int(fields[1]))), flush=True)
                continue
            if len(fields) not in (2, 3) or fields[0] != "run":
                raise ValueError("expected run <iterations> [alternate write index] or stop")
            alternate = int(fields[2]) if len(fields) == 3 else None
            print(json.dumps(run(fd, int(fields[1]), calls, alternate)), flush=True)
    finally:
        worker.shutdown()
        os.close(fd)


if __name__ == "__main__":
    main()
