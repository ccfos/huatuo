---
title: iotracing Performance Impact Report
type: docs
author: Tonghao Zhang @hao022
date: 2026-12-13
weight: 7
---

Report generated on December 13, 2026 at 06:59:11 EST.

## 1. Findings

With iotracing enabled, throughput, IOPS, and P99 completion latency were all within approximately **0.65%** of baseline in **200 of the 400 fio workloads (50%)**. In **360 workloads (90%)**, all three metrics were within approximately **2.91%** of baseline.

For each metric, rank the 400 absolute percentage changes from baseline in ascending order. P50 and P90 are the 200th and 360th values, respectively.

| Metric | P50 | P90 |
| --- | ---: | ---: |
| Throughput | 0.07% | 1.95% |
| IOPS | 0.07% | 1.95% |
| P99 completion latency | 0.58% | 2.27% |

The test covered 100 workloads for each of the four I/O patterns. The first two rounds compared fio with and without iotracing for each workload, yielding 800 pairs (1,600 fio runs).

## 2. Test environment

| Component | Configuration |
|---|---|
| CPU | x86_64, Intel(R) Xeon(R) CPU E5-2650 v3 @ 2.30GHz, 2 sockets, 20 physical cores, 20 logical CPUs, 2 NUMA nodes |
| Memory | 62.8 GiB |
| Disk | /dev/sda, PERC H730 Mini, 558.4 GiB |
| Network interfaces | eno1 Intel Corporation 82599ES 10-Gigabit SFI/SFP+ Network Connection (rev 01)<br>eno2 Intel Corporation 82599ES 10-Gigabit SFI/SFP+ Network Connection (rev 01)<br>eno3 Intel Corporation I350 Gigabit Network Connection (rev 01)<br>eno4 Intel Corporation I350 Gigabit Network Connection (rev 01)<br>enp6s0f0np0 Intel Corporation Ethernet Controller E810-C for QSFP (rev 02)<br>enp6s0f1np1 Intel Corporation Ethernet Controller E810-C for QSFP (rev 02) |
| Operating system | Ubuntu 22.04.5 LTS, Linux 6.8.0-138-generic, bare metal |
| Test file system | ext4, device /dev/mapper/vgubuntu-root, mount options rw,relatime,errors=remount-ro |
| fio (loadgen) | fio-3.28 |
| iotracing (factor) | iotracing:<br>   version:        2.3.0<br>   git_commit:     v2.3.0-885-g3de3fb398f14<br>   git_tree_state: clean<br>   build_time:     20261209233635<br>   go_version:     go1.26.3<br>   compiler:       gc<br>   platform:       linux/amd64 |
| sys-benchmark | v0.0.0-20261212152303-3965e9df0a02 (go1.26.3) 3965e9df0a0270af685644227b49b87205373df6 |

## 3. Test method

The test plan specified two rounds per workload. Each fio run had a 2-second warm-up and a 15-second measurement window. Each round paired a baseline run with a tracing run. Their order alternated between rounds.

The baseline ran fio alone. The tracing run started the same fio workload once the standalone iotracing process was ready. Both runs used the round number as the random seed.

- iotracing traced device `252:0`.
- fio used regular files on the host, with separate file sets for reads and writes and 32 MiB per job. Before each sample, the runner overwrote the test data and called `fsync` on each file.
- The runner scheduled fio to start 3 seconds after the final `fsync` completed and allowed up to 250 ms of delay.

To reproduce the test on another host, update `huatuo_dir`, `work_dir`, and `results_dir` in `bench.yaml`. From the directory containing that file, run `sys-benchmark run iotracing --config bench.yaml`.

The test matrix covered 400 combinations.

- fio used sequential read, sequential write, random read, and random write workloads.
- Queue depths per job were 1, 2, 4, 8, and 16.
- Block sizes were 4 KiB, 16 KiB, 64 KiB, 256 KiB, and 1 MiB.
- Job counts were 2, 4, 8, and 16.

For each metric, the baseline and tracing means used the same valid pairs. The reported P99 is the arithmetic mean of the per-round P99 latencies. Pooling all latency samples before calculating P99 can give a different result. The magnitude of a change alone does not establish statistical significance.

### Effect of the RAID controller cache on read throughput

With `direct=1`, fio reads bypass the Linux page cache but still pass through the RAID controller. During preparation, `fsync` requires previously written data to reach persistent storage. The controller may retain the written blocks in its cache after the sync completes. If a later read hits the same address in the cache, the controller can return the data without waiting for a member disk.

At a given queue depth, a run with more cache hits may complete more reads in the same measurement window. Cache state can therefore affect the throughput difference between the two runs. To give both runs similar starting conditions, the runner overwrote and synced the range to be read before each sample, then waited the same interval after the final sync before starting fio.

### Recorded baseline command

```sh
fio --name=huatuo-benchmark --ioengine=libaio --direct=1 \
    --directory=/root/my-workstation/sys-benchmark/_output/iotracing-16-cpus/runs/20261212T152746Z-ea80143b80f5/runtime/fio/read \
    --size=33554432 '--filename_format=job.$jobnum' --allow_file_create=0 \
    --cpus_allowed_policy=split --cpus_allowed=0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19 \
    --group_reporting --randrepeat=1 --randseed=1 --time_based --ramp_time=2 --runtime=15 \
    --output-format=json \
    --output=/root/my-workstation/sys-benchmark/_output/iotracing-16-cpus/runs/20261212T152746Z-ea80143b80f5/raw/case-001/001-baseline/fio.json \
    --numjobs=2 --rw=read --iodepth=1 --bs=4k
```

### Recorded commands with iotracing

```sh
/root/my-workstation/huatuo/_output/bin/iotracing \
    --bpf-path=/root/my-workstation/huatuo/_output/bpf/iotracing.o --device=252:0 --duration=137 \
    --output=json --max-process=4096 --max-files-per-process=4096 &
tracer_pid=$!
# The runner starts fio at the scheduled time after confirming that iotracing is ready.
fio --name=huatuo-benchmark --ioengine=libaio --direct=1 \
    --directory=/root/my-workstation/sys-benchmark/_output/iotracing-16-cpus/runs/20261212T152746Z-ea80143b80f5/runtime/fio/read \
    --size=33554432 '--filename_format=job.$jobnum' --allow_file_create=0 \
    --cpus_allowed_policy=split --cpus_allowed=0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19 \
    --group_reporting --randrepeat=1 --randseed=1 --time_based --ramp_time=2 --runtime=15 \
    --output-format=json \
    --output=/root/my-workstation/sys-benchmark/_output/iotracing-16-cpus/runs/20261212T152746Z-ea80143b80f5/raw/case-001/001-candidate/fio.json \
    --numjobs=2 --rw=read --iodepth=1 --bs=4k
kill -TERM "$tracer_pid"
wait "$tracer_pid"
```

## 4. Results

### Performance charts

- [By I/O block size (PNG)](https://huatuo.tech/img/docs/2026-12-13-iotracing-fio-benchmark-block-size.png)
- [By number of concurrent jobs (PNG)](https://huatuo.tech/img/docs/2026-12-13-iotracing-fio-benchmark-job-count.png)
- [By queue depth per job (PNG)](https://huatuo.tech/img/docs/2026-12-13-iotracing-fio-benchmark-queue-depth-per-job.png)

### Throughput changes by I/O pattern

For each I/O pattern, the table shows the queue depth and job count with throughput measurements for the most block sizes. Ties go first to the greater queue depth per job, then to the greater job count. Each percentage is the change in throughput with iotracing relative to baseline.

| I/O pattern | Queue depth per job | Jobs | 4 KiB | 16 KiB | 64 KiB | 256 KiB | 1 MiB |
|---|---:|---:|---:|---:|---:|---:|---:|
| Sequential read | 16 | 16 | -0.32% | +0.07% | +0.02% | +0.06% | +0.03% |
| Sequential write | 16 | 16 | -0.08% | -0.06% | +0.05% | +0.06% | +0.00% |
| Random read | 16 | 16 | +0.15% | -0.11% | +0.03% | +0.03% | +0.01% |
| Random write | 16 | 16 | +0.03% | +0.16% | -0.03% | +0.06% | +0.00% |

### Detailed measurements

Change is the mean with iotracing minus the baseline mean. Parentheses show the change as a percentage of the baseline mean.

| I/O pattern | Queue depth per job | Block size | Jobs | Valid pairs | Metric | Baseline | With iotracing | Change |
|---|---:|---|---:|---:|---|---:|---:|---:|
| Sequential read | 1 | 4 KiB | 2 | 2/2 | MiB/s | 163.9143 | 156.8183 | -7.0960 (-4.33%) |
| Sequential read | 1 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.0576 | 0.0581 | +0.0005 (+0.89%) |
| Sequential read | 1 | 4 KiB | 2 | 2/2 | IOPS | 41962.0359 | 40145.4570 | -1816.5789 (-4.33%) |
| Sequential read | 1 | 16 KiB | 2 | 2/2 | MiB/s | 594.4083 | 570.8734 | -23.5349 (-3.96%) |
| Sequential read | 1 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.0650 | 0.0648 | -0.0003 (-0.39%) |
| Sequential read | 1 | 16 KiB | 2 | 2/2 | IOPS | 38042.0972 | 36535.8309 | -1506.2662 (-3.96%) |
| Sequential read | 1 | 64 KiB | 2 | 2/2 | MiB/s | 2105.3680 | 2011.1638 | -94.2041 (-4.47%) |
| Sequential read | 1 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.0686 | 0.0667 | -0.0019 (-2.80%) |
| Sequential read | 1 | 64 KiB | 2 | 2/2 | IOPS | 33685.8543 | 32178.6214 | -1507.2329 (-4.47%) |
| Sequential read | 1 | 256 KiB | 2 | 2/2 | MiB/s | 3474.9100 | 3408.4644 | -66.4456 (-1.91%) |
| Sequential read | 1 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.1224 | 0.1234 | +0.0010 (+0.84%) |
| Sequential read | 1 | 256 KiB | 2 | 2/2 | IOPS | 13899.5400 | 13633.8244 | -265.7156 (-1.91%) |
| Sequential read | 1 | 1 MiB | 2 | 2/2 | MiB/s | 5622.6918 | 5609.1927 | -13.4991 (-0.24%) |
| Sequential read | 1 | 1 MiB | 2 | 2/2 | P99 (ms) | 0.2683 | 0.2806 | +0.0123 (+4.58%) |
| Sequential read | 1 | 1 MiB | 2 | 2/2 | IOPS | 5622.6585 | 5609.1594 | -13.4991 (-0.24%) |
| Sequential read | 2 | 4 KiB | 2 | 2/2 | MiB/s | 232.9774 | 235.8909 | +2.9135 (+1.25%) |
| Sequential read | 2 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.0840 | 0.0835 | -0.0005 (-0.61%) |
| Sequential read | 2 | 4 KiB | 2 | 2/2 | IOPS | 59642.0239 | 60387.9075 | +745.8836 (+1.25%) |
| Sequential read | 2 | 16 KiB | 2 | 2/2 | MiB/s | 904.3673 | 923.7983 | +19.4310 (+2.15%) |
| Sequential read | 2 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.0860 | 0.0850 | -0.0010 (-1.19%) |
| Sequential read | 2 | 16 KiB | 2 | 2/2 | IOPS | 57879.3747 | 59122.8918 | +1243.5171 (+2.15%) |
| Sequential read | 2 | 64 KiB | 2 | 2/2 | MiB/s | 3263.9824 | 3126.2687 | -137.7137 (-4.22%) |
| Sequential read | 2 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.0906 | 0.0932 | +0.0026 (+2.82%) |
| Sequential read | 2 | 64 KiB | 2 | 2/2 | IOPS | 52223.4851 | 50020.0987 | -2203.3864 (-4.22%) |
| Sequential read | 2 | 256 KiB | 2 | 2/2 | MiB/s | 5598.4489 | 5612.2342 | +13.7853 (+0.25%) |
| Sequential read | 2 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.1874 | 0.1802 | -0.0072 (-3.83%) |
| Sequential read | 2 | 256 KiB | 2 | 2/2 | IOPS | 22393.5956 | 22448.7034 | +55.1078 (+0.25%) |
| Sequential read | 2 | 1 MiB | 2 | 2/2 | MiB/s | 5716.6856 | 5716.0856 | -0.6000 (-0.01%) |
| Sequential read | 2 | 1 MiB | 2 | 2/2 | P99 (ms) | 0.6840 | 0.6881 | +0.0041 (+0.60%) |
| Sequential read | 2 | 1 MiB | 2 | 2/2 | IOPS | 5716.5189 | 5715.8856 | -0.6333 (-0.01%) |
| Sequential read | 4 | 4 KiB | 2 | 2/2 | MiB/s | 331.8904 | 327.9905 | -3.8999 (-1.18%) |
| Sequential read | 4 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.1219 | 0.1224 | +0.0005 (+0.42%) |
| Sequential read | 4 | 4 KiB | 2 | 2/2 | IOPS | 84963.4691 | 83965.1023 | -998.3668 (-1.18%) |
| Sequential read | 4 | 16 KiB | 2 | 2/2 | MiB/s | 1281.4760 | 1281.2964 | -0.1797 (-0.01%) |
| Sequential read | 4 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.1254 | 0.1244 | -0.0010 (-0.82%) |
| Sequential read | 4 | 16 KiB | 2 | 2/2 | IOPS | 82013.9991 | 82002.4998 | -11.4992 (-0.01%) |
| Sequential read | 4 | 64 KiB | 2 | 2/2 | MiB/s | 4666.1368 | 4629.3935 | -36.7434 (-0.79%) |
| Sequential read | 4 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.1341 | 0.1341 | +0.0000 (+0.00%) |
| Sequential read | 4 | 64 KiB | 2 | 2/2 | IOPS | 74657.6895 | 74069.8287 | -587.8608 (-0.79%) |
| Sequential read | 4 | 256 KiB | 2 | 2/2 | MiB/s | 5685.9543 | 5685.8709 | -0.0833 (-0.00%) |
| Sequential read | 4 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.4014 | 0.3994 | -0.0020 (-0.51%) |
| Sequential read | 4 | 256 KiB | 2 | 2/2 | IOPS | 22743.3504 | 22742.9838 | -0.3666 (-0.00%) |
| Sequential read | 4 | 1 MiB | 2 | 2/2 | MiB/s | 5716.0045 | 5715.8046 | -0.2000 (-0.00%) |
| Sequential read | 4 | 1 MiB | 2 | 2/2 | P99 (ms) | 1.4008 | 1.3763 | -0.0246 (-1.75%) |
| Sequential read | 4 | 1 MiB | 2 | 2/2 | IOPS | 5715.5713 | 5715.3380 | -0.2333 (-0.00%) |
| Sequential read | 8 | 4 KiB | 2 | 2/2 | MiB/s | 395.0278 | 394.5415 | -0.4863 (-0.12%) |
| Sequential read | 8 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.2017 | 0.1997 | -0.0020 (-1.02%) |
| Sequential read | 8 | 4 KiB | 2 | 2/2 | IOPS | 101126.1583 | 101001.5999 | -124.5584 (-0.12%) |
| Sequential read | 8 | 16 KiB | 2 | 2/2 | MiB/s | 1598.0372 | 1586.8531 | -11.1842 (-0.70%) |
| Sequential read | 8 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.1864 | 0.1915 | +0.0051 (+2.75%) |
| Sequential read | 8 | 16 KiB | 2 | 2/2 | IOPS | 102273.3484 | 101557.5628 | -715.7856 (-0.70%) |
| Sequential read | 8 | 64 KiB | 2 | 2/2 | MiB/s | 5650.1025 | 5643.6363 | -6.4662 (-0.11%) |
| Sequential read | 8 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.2079 | 0.2089 | +0.0010 (+0.49%) |
| Sequential read | 8 | 64 KiB | 2 | 2/2 | IOPS | 90400.6400 | 90297.1469 | -103.4931 (-0.11%) |
| Sequential read | 8 | 256 KiB | 2 | 2/2 | MiB/s | 5697.5368 | 5697.4202 | -0.1167 (-0.00%) |
| Sequential read | 8 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.8438 | 0.8315 | -0.0123 (-1.46%) |
| Sequential read | 8 | 256 KiB | 2 | 2/2 | IOPS | 22789.1141 | 22788.6474 | -0.4666 (-0.00%) |
| Sequential read | 8 | 1 MiB | 2 | 2/2 | MiB/s | 5716.3567 | 5716.0235 | -0.3333 (-0.01%) |
| Sequential read | 8 | 1 MiB | 2 | 2/2 | P99 (ms) | 2.9491 | 2.9491 | +0.0000 (+0.00%) |
| Sequential read | 8 | 1 MiB | 2 | 2/2 | IOPS | 5715.3903 | 5715.0237 | -0.3666 (-0.01%) |
| Sequential read | 16 | 4 KiB | 2 | 2/2 | MiB/s | 467.8519 | 466.5736 | -1.2783 (-0.27%) |
| Sequential read | 16 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.3564 | 0.3523 | -0.0041 (-1.15%) |
| Sequential read | 16 | 4 KiB | 2 | 2/2 | IOPS | 119768.0199 | 119440.7706 | -327.2493 (-0.27%) |
| Sequential read | 16 | 16 KiB | 2 | 2/2 | MiB/s | 1784.1165 | 1782.5707 | -1.5457 (-0.09%) |
| Sequential read | 16 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.3297 | 0.3297 | +0.0000 (+0.00%) |
| Sequential read | 16 | 16 KiB | 2 | 2/2 | IOPS | 114181.3212 | 114082.4278 | -98.8934 (-0.09%) |
| Sequential read | 16 | 64 KiB | 2 | 2/2 | MiB/s | 5691.7705 | 5692.6101 | +0.8395 (+0.01%) |
| Sequential read | 16 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.3871 | 0.3912 | +0.0041 (+1.06%) |
| Sequential read | 16 | 64 KiB | 2 | 2/2 | IOPS | 91066.2289 | 91079.6614 | +13.4324 (+0.01%) |
| Sequential read | 16 | 256 KiB | 2 | 2/2 | MiB/s | 5698.8235 | 5697.3654 | -1.4581 (-0.03%) |
| Sequential read | 16 | 256 KiB | 2 | 2/2 | P99 (ms) | 1.6794 | 1.6220 | -0.0573 (-3.41%) |
| Sequential read | 16 | 256 KiB | 2 | 2/2 | IOPS | 22793.1942 | 22787.3284 | -5.8659 (-0.03%) |
| Sequential read | 16 | 1 MiB | 2 | 2/2 | MiB/s | 5716.8133 | 5716.3801 | -0.4332 (-0.01%) |
| Sequential read | 16 | 1 MiB | 2 | 2/2 | P99 (ms) | 5.7016 | 5.7016 | +0.0000 (+0.00%) |
| Sequential read | 16 | 1 MiB | 2 | 2/2 | IOPS | 5714.7474 | 5714.3143 | -0.4332 (-0.01%) |
| Sequential write | 1 | 4 KiB | 2 | 2/2 | MiB/s | 146.8855 | 140.0114 | -6.8742 (-4.68%) |
| Sequential write | 1 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.0479 | 0.0499 | +0.0020 (+4.28%) |
| Sequential write | 1 | 4 KiB | 2 | 2/2 | IOPS | 37602.6932 | 35842.8771 | -1759.8160 (-4.68%) |
| Sequential write | 1 | 16 KiB | 2 | 2/2 | MiB/s | 527.7492 | 525.1129 | -2.6363 (-0.50%) |
| Sequential write | 1 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.0522 | 0.0527 | +0.0005 (+0.98%) |
| Sequential write | 1 | 16 KiB | 2 | 2/2 | IOPS | 33775.8816 | 33607.2262 | -168.6554 (-0.50%) |
| Sequential write | 1 | 64 KiB | 2 | 2/2 | MiB/s | 1676.4632 | 1712.8462 | +36.3830 (+2.17%) |
| Sequential write | 1 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.0804 | 0.0804 | +0.0000 (+0.00%) |
| Sequential write | 1 | 64 KiB | 2 | 2/2 | IOPS | 26823.2784 | 27405.4396 | +582.1612 (+2.17%) |
| Sequential write | 1 | 256 KiB | 2 | 2/2 | MiB/s | 3152.4065 | 3081.4946 | -70.9119 (-2.25%) |
| Sequential write | 1 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.1341 | 0.1352 | +0.0010 (+0.76%) |
| Sequential write | 1 | 256 KiB | 2 | 2/2 | IOPS | 12609.5927 | 12325.9783 | -283.6144 (-2.25%) |
| Sequential write | 1 | 1 MiB | 2 | 2/2 | MiB/s | 5218.8521 | 5151.6566 | -67.1955 (-1.29%) |
| Sequential write | 1 | 1 MiB | 2 | 2/2 | P99 (ms) | 0.2970 | 0.3011 | +0.0041 (+1.38%) |
| Sequential write | 1 | 1 MiB | 2 | 2/2 | IOPS | 5218.7854 | 5151.6232 | -67.1622 (-1.29%) |
| Sequential write | 2 | 4 KiB | 2 | 2/2 | MiB/s | 231.8753 | 230.9471 | -0.9282 (-0.40%) |
| Sequential write | 2 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.0809 | 0.0804 | -0.0005 (-0.63%) |
| Sequential write | 2 | 4 KiB | 2 | 2/2 | IOPS | 59359.9427 | 59122.2585 | -237.6842 (-0.40%) |
| Sequential write | 2 | 16 KiB | 2 | 2/2 | MiB/s | 878.6550 | 883.4208 | +4.7658 (+0.54%) |
| Sequential write | 2 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.0860 | 0.0865 | +0.0005 (+0.60%) |
| Sequential write | 2 | 16 KiB | 2 | 2/2 | IOPS | 56233.7844 | 56538.7641 | +304.9797 (+0.54%) |
| Sequential write | 2 | 64 KiB | 2 | 2/2 | MiB/s | 3263.7387 | 3202.7865 | -60.9522 (-1.87%) |
| Sequential write | 2 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.0906 | 0.0911 | +0.0005 (+0.56%) |
| Sequential write | 2 | 64 KiB | 2 | 2/2 | IOPS | 52219.6187 | 51244.3170 | -975.3016 (-1.87%) |
| Sequential write | 2 | 256 KiB | 2 | 2/2 | MiB/s | 5953.9447 | 5937.9791 | -15.9656 (-0.27%) |
| Sequential write | 2 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.1976 | 0.2007 | +0.0031 (+1.55%) |
| Sequential write | 2 | 256 KiB | 2 | 2/2 | IOPS | 23815.6123 | 23751.7166 | -63.8957 (-0.27%) |
| Sequential write | 2 | 1 MiB | 2 | 2/2 | MiB/s | 6504.5997 | 6497.5002 | -7.0995 (-0.11%) |
| Sequential write | 2 | 1 MiB | 2 | 2/2 | P99 (ms) | 0.5898 | 0.5857 | -0.0041 (-0.69%) |
| Sequential write | 2 | 1 MiB | 2 | 2/2 | IOPS | 6504.3997 | 6497.2668 | -7.1329 (-0.11%) |
| Sequential write | 4 | 4 KiB | 2 | 2/2 | MiB/s | 339.6732 | 332.7260 | -6.9472 (-2.05%) |
| Sequential write | 4 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.1132 | 0.1157 | +0.0026 (+2.26%) |
| Sequential write | 4 | 4 KiB | 2 | 2/2 | IOPS | 86955.8363 | 85177.3215 | -1778.5148 (-2.05%) |
| Sequential write | 4 | 16 KiB | 2 | 2/2 | MiB/s | 1312.1370 | 1273.2344 | -38.9026 (-2.96%) |
| Sequential write | 4 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.1188 | 0.1234 | +0.0046 (+3.88%) |
| Sequential write | 4 | 16 KiB | 2 | 2/2 | IOPS | 83976.2349 | 81486.5342 | -2489.7007 (-2.96%) |
| Sequential write | 4 | 64 KiB | 2 | 2/2 | MiB/s | 4422.1344 | 4356.6304 | -65.5040 (-1.48%) |
| Sequential write | 4 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.1413 | 0.1413 | +0.0000 (+0.00%) |
| Sequential write | 4 | 64 KiB | 2 | 2/2 | IOPS | 70753.6498 | 69705.6530 | -1047.9968 (-1.48%) |
| Sequential write | 4 | 256 KiB | 2 | 2/2 | MiB/s | 6436.3959 | 6447.4202 | +11.0243 (+0.17%) |
| Sequential write | 4 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.3789 | 0.3768 | -0.0020 (-0.54%) |
| Sequential write | 4 | 256 KiB | 2 | 2/2 | IOPS | 25745.1170 | 25789.2141 | +44.0971 (+0.17%) |
| Sequential write | 4 | 1 MiB | 2 | 2/2 | MiB/s | 6507.9328 | 6502.7330 | -5.1998 (-0.08%) |
| Sequential write | 4 | 1 MiB | 2 | 2/2 | P99 (ms) | 1.2042 | 1.1960 | -0.0082 (-0.68%) |
| Sequential write | 4 | 1 MiB | 2 | 2/2 | IOPS | 6507.4662 | 6502.2330 | -5.2331 (-0.08%) |
| Sequential write | 8 | 4 KiB | 2 | 2/2 | MiB/s | 389.2166 | 387.6048 | -1.6119 (-0.41%) |
| Sequential write | 8 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.1833 | 0.1864 | +0.0031 (+1.68%) |
| Sequential write | 8 | 4 KiB | 2 | 2/2 | IOPS | 99638.3908 | 99225.8516 | -412.5392 (-0.41%) |
| Sequential write | 8 | 16 KiB | 2 | 2/2 | MiB/s | 1506.7886 | 1496.7179 | -10.0707 (-0.67%) |
| Sequential write | 8 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.1935 | 0.1997 | +0.0061 (+3.17%) |
| Sequential write | 8 | 16 KiB | 2 | 2/2 | IOPS | 96433.5044 | 95788.9141 | -644.5904 (-0.67%) |
| Sequential write | 8 | 64 KiB | 2 | 2/2 | MiB/s | 4010.9347 | 4001.3876 | -9.5471 (-0.24%) |
| Sequential write | 8 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.3133 | 0.3133 | +0.0000 (+0.00%) |
| Sequential write | 8 | 64 KiB | 2 | 2/2 | IOPS | 64173.9551 | 64021.1682 | -152.7868 (-0.24%) |
| Sequential write | 8 | 256 KiB | 2 | 2/2 | MiB/s | 6459.6277 | 6463.4608 | +3.8331 (+0.06%) |
| Sequential write | 8 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.7209 | 0.7373 | +0.0164 (+2.27%) |
| Sequential write | 8 | 256 KiB | 2 | 2/2 | IOPS | 25837.5442 | 25852.8431 | +15.2990 (+0.06%) |
| Sequential write | 8 | 1 MiB | 2 | 2/2 | MiB/s | 6500.2999 | 6500.8665 | +0.5666 (+0.01%) |
| Sequential write | 8 | 1 MiB | 2 | 2/2 | P99 (ms) | 2.4740 | 2.4412 | -0.0328 (-1.32%) |
| Sequential write | 8 | 1 MiB | 2 | 2/2 | IOPS | 6499.3001 | 6499.8334 | +0.5332 (+0.01%) |
| Sequential write | 16 | 4 KiB | 2 | 2/2 | MiB/s | 414.8899 | 414.4967 | -0.3932 (-0.09%) |
| Sequential write | 16 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.3318 | 0.3318 | -0.0000 (-0.00%) |
| Sequential write | 16 | 4 KiB | 2 | 2/2 | IOPS | 106209.7527 | 106109.0927 | -100.6600 (-0.09%) |
| Sequential write | 16 | 16 KiB | 2 | 2/2 | MiB/s | 1613.7773 | 1613.8424 | +0.0651 (+0.00%) |
| Sequential write | 16 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.3400 | 0.3400 | +0.0000 (+0.00%) |
| Sequential write | 16 | 16 KiB | 2 | 2/2 | IOPS | 103279.6814 | 103283.8144 | +4.1331 (+0.00%) |
| Sequential write | 16 | 64 KiB | 2 | 2/2 | MiB/s | 5839.4440 | 5678.4735 | -160.9705 (-2.76%) |
| Sequential write | 16 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.4096 | 0.4239 | +0.0143 (+3.50%) |
| Sequential write | 16 | 64 KiB | 2 | 2/2 | IOPS | 93429.0047 | 90853.4431 | -2575.5616 (-2.76%) |
| Sequential write | 16 | 256 KiB | 2 | 2/2 | MiB/s | 6471.5871 | 6472.9869 | +1.3998 (+0.02%) |
| Sequential write | 16 | 256 KiB | 2 | 2/2 | P99 (ms) | 1.4254 | 1.4336 | +0.0082 (+0.57%) |
| Sequential write | 16 | 256 KiB | 2 | 2/2 | IOPS | 25884.2821 | 25889.8813 | +5.5993 (+0.02%) |
| Sequential write | 16 | 1 MiB | 2 | 2/2 | MiB/s | 6478.2739 | 6473.6754 | -4.5985 (-0.07%) |
| Sequential write | 16 | 1 MiB | 2 | 2/2 | P99 (ms) | 4.9807 | 4.9807 | +0.0000 (+0.00%) |
| Sequential write | 16 | 1 MiB | 2 | 2/2 | IOPS | 6476.1746 | 6471.6428 | -4.5318 (-0.07%) |
| Random read | 1 | 4 KiB | 2 | 2/2 | MiB/s | 156.7110 | 149.7106 | -7.0004 (-4.47%) |
| Random read | 1 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.0609 | 0.0589 | -0.0020 (-3.36%) |
| Random read | 1 | 4 KiB | 2 | 2/2 | IOPS | 40117.9255 | 38325.8783 | -1792.0472 (-4.47%) |
| Random read | 1 | 16 KiB | 2 | 2/2 | MiB/s | 548.6051 | 541.9113 | -6.6938 (-1.22%) |
| Random read | 1 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.0671 | 0.0660 | -0.0010 (-1.53%) |
| Random read | 1 | 16 KiB | 2 | 2/2 | IOPS | 35110.7260 | 34682.2212 | -428.5048 (-1.22%) |
| Random read | 1 | 64 KiB | 2 | 2/2 | MiB/s | 2096.9581 | 2015.5635 | -81.3946 (-3.88%) |
| Random read | 1 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.0666 | 0.0681 | +0.0015 (+2.31%) |
| Random read | 1 | 64 KiB | 2 | 2/2 | IOPS | 33551.2632 | 32248.9834 | -1302.2798 (-3.88%) |
| Random read | 1 | 256 KiB | 2 | 2/2 | MiB/s | 3474.0851 | 3414.5640 | -59.5210 (-1.71%) |
| Random read | 1 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.1229 | 0.1224 | -0.0005 (-0.42%) |
| Random read | 1 | 256 KiB | 2 | 2/2 | IOPS | 13896.3402 | 13658.1561 | -238.1841 (-1.71%) |
| Random read | 1 | 1 MiB | 2 | 2/2 | MiB/s | 5612.3925 | 5616.3589 | +3.9664 (+0.07%) |
| Random read | 1 | 1 MiB | 2 | 2/2 | P99 (ms) | 0.2785 | 0.2785 | +0.0000 (+0.00%) |
| Random read | 1 | 1 MiB | 2 | 2/2 | IOPS | 5612.3592 | 5616.2922 | +3.9331 (+0.07%) |
| Random read | 2 | 4 KiB | 2 | 2/2 | MiB/s | 238.6142 | 237.9262 | -0.6880 (-0.29%) |
| Random read | 2 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.0860 | 0.0860 | +0.0000 (+0.00%) |
| Random read | 2 | 4 KiB | 2 | 2/2 | IOPS | 61085.0277 | 60908.9061 | -176.1216 (-0.29%) |
| Random read | 2 | 16 KiB | 2 | 2/2 | MiB/s | 924.4665 | 894.3789 | -30.0876 (-3.25%) |
| Random read | 2 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.0870 | 0.0876 | +0.0005 (+0.59%) |
| Random read | 2 | 16 KiB | 2 | 2/2 | IOPS | 59165.6556 | 57240.0507 | -1925.6050 (-3.25%) |
| Random read | 2 | 64 KiB | 2 | 2/2 | MiB/s | 3162.1871 | 3230.0597 | +67.8726 (+2.15%) |
| Random read | 2 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.0922 | 0.0916 | -0.0005 (-0.56%) |
| Random read | 2 | 64 KiB | 2 | 2/2 | IOPS | 50594.8270 | 51680.8213 | +1085.9943 (+2.15%) |
| Random read | 2 | 256 KiB | 2 | 2/2 | MiB/s | 5614.4840 | 5607.0679 | -7.4162 (-0.13%) |
| Random read | 2 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.1812 | 0.1853 | +0.0041 (+2.26%) |
| Random read | 2 | 256 KiB | 2 | 2/2 | IOPS | 22457.7695 | 22428.0048 | -29.7647 (-0.13%) |
| Random read | 2 | 1 MiB | 2 | 2/2 | MiB/s | 5716.4189 | 5716.0523 | -0.3666 (-0.01%) |
| Random read | 2 | 1 MiB | 2 | 2/2 | P99 (ms) | 0.6799 | 0.6840 | +0.0041 (+0.60%) |
| Random read | 2 | 1 MiB | 2 | 2/2 | IOPS | 5716.2189 | 5715.8856 | -0.3333 (-0.01%) |
| Random read | 4 | 4 KiB | 2 | 2/2 | MiB/s | 334.7209 | 330.8266 | -3.8943 (-1.16%) |
| Random read | 4 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.1275 | 0.1275 | +0.0000 (+0.00%) |
| Random read | 4 | 4 KiB | 2 | 2/2 | IOPS | 85688.1208 | 84691.1873 | -996.9335 (-1.16%) |
| Random read | 4 | 16 KiB | 2 | 2/2 | MiB/s | 1245.6180 | 1242.0339 | -3.5841 (-0.29%) |
| Random read | 4 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.1321 | 0.1331 | +0.0010 (+0.78%) |
| Random read | 4 | 16 KiB | 2 | 2/2 | IOPS | 79719.0521 | 79489.7340 | -229.3180 (-0.29%) |
| Random read | 4 | 64 KiB | 2 | 2/2 | MiB/s | 4712.1359 | 4656.3146 | -55.8213 (-1.18%) |
| Random read | 4 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.1362 | 0.1362 | +0.0000 (+0.00%) |
| Random read | 4 | 64 KiB | 2 | 2/2 | IOPS | 75393.6738 | 74500.5333 | -893.1405 (-1.18%) |
| Random read | 4 | 256 KiB | 2 | 2/2 | MiB/s | 5673.2718 | 5674.3717 | +1.0999 (+0.02%) |
| Random read | 4 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.4936 | 0.4956 | +0.0020 (+0.41%) |
| Random read | 4 | 256 KiB | 2 | 2/2 | IOPS | 22692.5872 | 22697.0202 | +4.4330 (+0.02%) |
| Random read | 4 | 1 MiB | 2 | 2/2 | MiB/s | 5716.7044 | 5716.5045 | -0.2000 (-0.00%) |
| Random read | 4 | 1 MiB | 2 | 2/2 | P99 (ms) | 1.3681 | 1.3435 | -0.0246 (-1.80%) |
| Random read | 4 | 1 MiB | 2 | 2/2 | IOPS | 5716.2045 | 5716.0379 | -0.1666 (-0.00%) |
| Random read | 8 | 4 KiB | 2 | 2/2 | MiB/s | 397.0726 | 396.6492 | -0.4234 (-0.11%) |
| Random read | 8 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.2089 | 0.2068 | -0.0020 (-0.98%) |
| Random read | 8 | 4 KiB | 2 | 2/2 | IOPS | 101649.6234 | 101541.1973 | -108.4261 (-0.11%) |
| Random read | 8 | 16 KiB | 2 | 2/2 | MiB/s | 1540.3770 | 1530.1303 | -10.2467 (-0.67%) |
| Random read | 8 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.2017 | 0.2079 | +0.0061 (+3.05%) |
| Random read | 8 | 16 KiB | 2 | 2/2 | IOPS | 98583.1945 | 97927.3382 | -655.8563 (-0.67%) |
| Random read | 8 | 64 KiB | 2 | 2/2 | MiB/s | 5655.4542 | 5641.6774 | -13.7768 (-0.24%) |
| Random read | 8 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.2130 | 0.2150 | +0.0020 (+0.96%) |
| Random read | 8 | 64 KiB | 2 | 2/2 | IOPS | 90486.2343 | 90265.8390 | -220.3952 (-0.24%) |
| Random read | 8 | 256 KiB | 2 | 2/2 | MiB/s | 5698.6868 | 5697.7535 | -0.9333 (-0.02%) |
| Random read | 8 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.8888 | 0.8765 | -0.0123 (-1.38%) |
| Random read | 8 | 256 KiB | 2 | 2/2 | IOPS | 22793.6804 | 22789.9473 | -3.7331 (-0.02%) |
| Random read | 8 | 1 MiB | 2 | 2/2 | MiB/s | 5716.2234 | 5716.2901 | +0.0667 (+0.00%) |
| Random read | 8 | 1 MiB | 2 | 2/2 | P99 (ms) | 2.7853 | 2.7853 | +0.0000 (+0.00%) |
| Random read | 8 | 1 MiB | 2 | 2/2 | IOPS | 5715.2236 | 5715.3236 | +0.1000 (+0.00%) |
| Random read | 16 | 4 KiB | 2 | 2/2 | MiB/s | 435.5642 | 434.7810 | -0.7832 (-0.18%) |
| Random read | 16 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.4157 | 0.4198 | +0.0041 (+0.99%) |
| Random read | 16 | 4 KiB | 2 | 2/2 | IOPS | 111502.3665 | 111301.8465 | -200.5200 (-0.18%) |
| Random read | 16 | 16 KiB | 2 | 2/2 | MiB/s | 1708.1825 | 1708.8522 | +0.6697 (+0.04%) |
| Random read | 16 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.3625 | 0.3604 | -0.0020 (-0.56%) |
| Random read | 16 | 16 KiB | 2 | 2/2 | IOPS | 109321.6119 | 109364.4757 | +42.8638 (+0.04%) |
| Random read | 16 | 64 KiB | 2 | 2/2 | MiB/s | 5692.6976 | 5690.7269 | -1.9707 (-0.03%) |
| Random read | 16 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.3973 | 0.3994 | +0.0020 (+0.52%) |
| Random read | 16 | 64 KiB | 2 | 2/2 | IOPS | 91081.1279 | 91049.5634 | -31.5646 (-0.03%) |
| Random read | 16 | 256 KiB | 2 | 2/2 | MiB/s | 5697.1904 | 5696.1988 | -0.9915 (-0.02%) |
| Random read | 16 | 256 KiB | 2 | 2/2 | P99 (ms) | 1.4500 | 1.4909 | +0.0410 (+2.82%) |
| Random read | 16 | 256 KiB | 2 | 2/2 | IOPS | 22786.6618 | 22782.7956 | -3.8662 (-0.02%) |
| Random read | 16 | 1 MiB | 2 | 2/2 | MiB/s | 5715.2806 | 5716.3468 | +1.0662 (+0.02%) |
| Random read | 16 | 1 MiB | 2 | 2/2 | P99 (ms) | 5.6361 | 5.6033 | -0.0328 (-0.58%) |
| Random read | 16 | 1 MiB | 2 | 2/2 | IOPS | 5713.2147 | 5714.2810 | +1.0662 (+0.02%) |
| Random write | 1 | 4 KiB | 2 | 2/2 | MiB/s | 147.7308 | 144.9885 | -2.7423 (-1.86%) |
| Random write | 1 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.0657 | 0.0671 | +0.0014 (+2.14%) |
| Random write | 1 | 4 KiB | 2 | 2/2 | IOPS | 37819.0121 | 37117.0255 | -701.9865 (-1.86%) |
| Random write | 1 | 16 KiB | 2 | 2/2 | MiB/s | 540.8020 | 515.5391 | -25.2629 (-4.67%) |
| Random write | 1 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.0681 | 0.0696 | +0.0015 (+2.26%) |
| Random write | 1 | 16 KiB | 2 | 2/2 | IOPS | 34611.3259 | 32994.4670 | -1616.8589 (-4.67%) |
| Random write | 1 | 64 KiB | 2 | 2/2 | MiB/s | 1696.2244 | 1666.6035 | -29.6209 (-1.75%) |
| Random write | 1 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.0717 | 0.0742 | +0.0026 (+3.57%) |
| Random write | 1 | 64 KiB | 2 | 2/2 | IOPS | 27139.5574 | 26665.5223 | -474.0351 (-1.75%) |
| Random write | 1 | 256 KiB | 2 | 2/2 | MiB/s | 3176.5799 | 3101.7349 | -74.8450 (-2.36%) |
| Random write | 1 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.1295 | 0.1321 | +0.0026 (+1.98%) |
| Random write | 1 | 256 KiB | 2 | 2/2 | IOPS | 12706.2529 | 12406.9395 | -299.3134 (-2.36%) |
| Random write | 1 | 1 MiB | 2 | 2/2 | MiB/s | 5338.0775 | 5285.5143 | -52.5632 (-0.98%) |
| Random write | 1 | 1 MiB | 2 | 2/2 | P99 (ms) | 0.2724 | 0.2765 | +0.0041 (+1.50%) |
| Random write | 1 | 1 MiB | 2 | 2/2 | IOPS | 5338.0108 | 5285.4810 | -52.5298 (-0.98%) |
| Random write | 2 | 4 KiB | 2 | 2/2 | MiB/s | 226.2680 | 218.0398 | -8.2282 (-3.64%) |
| Random write | 2 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.0886 | 0.0906 | +0.0020 (+2.31%) |
| Random write | 2 | 4 KiB | 2 | 2/2 | IOPS | 57924.3717 | 55818.0121 | -2106.3596 (-3.64%) |
| Random write | 2 | 16 KiB | 2 | 2/2 | MiB/s | 859.0360 | 852.9827 | -6.0532 (-0.70%) |
| Random write | 2 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.0911 | 0.0916 | +0.0005 (+0.56%) |
| Random write | 2 | 16 KiB | 2 | 2/2 | IOPS | 54978.1348 | 54590.7273 | -387.4075 (-0.70%) |
| Random write | 2 | 64 KiB | 2 | 2/2 | MiB/s | 3267.5780 | 3201.8407 | -65.7373 (-2.01%) |
| Random write | 2 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.0906 | 0.0916 | +0.0010 (+1.13%) |
| Random write | 2 | 64 KiB | 2 | 2/2 | IOPS | 52281.0813 | 51229.2847 | -1051.7965 (-2.01%) |
| Random write | 2 | 256 KiB | 2 | 2/2 | MiB/s | 5984.3344 | 5988.9924 | +4.6580 (+0.08%) |
| Random write | 2 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.1976 | 0.1966 | -0.0010 (-0.52%) |
| Random write | 2 | 256 KiB | 2 | 2/2 | IOPS | 23937.0709 | 23955.7696 | +18.6988 (+0.08%) |
| Random write | 2 | 1 MiB | 2 | 2/2 | MiB/s | 6506.3996 | 6496.7669 | -9.6327 (-0.15%) |
| Random write | 2 | 1 MiB | 2 | 2/2 | P99 (ms) | 0.5652 | 0.5898 | +0.0246 (+4.35%) |
| Random write | 2 | 1 MiB | 2 | 2/2 | IOPS | 6506.1996 | 6496.5336 | -9.6660 (-0.15%) |
| Random write | 4 | 4 KiB | 2 | 2/2 | MiB/s | 324.0919 | 317.0569 | -7.0351 (-2.17%) |
| Random write | 4 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.1224 | 0.1265 | +0.0041 (+3.35%) |
| Random write | 4 | 4 KiB | 2 | 2/2 | IOPS | 82967.0355 | 81166.0223 | -1801.0133 (-2.17%) |
| Random write | 4 | 16 KiB | 2 | 2/2 | MiB/s | 1267.6546 | 1240.7063 | -26.9482 (-2.13%) |
| Random write | 4 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.1260 | 0.1300 | +0.0041 (+3.25%) |
| Random write | 4 | 16 KiB | 2 | 2/2 | IOPS | 81129.3914 | 79404.7064 | -1724.6850 (-2.13%) |
| Random write | 4 | 64 KiB | 2 | 2/2 | MiB/s | 4416.8118 | 4359.1011 | -57.7107 (-1.31%) |
| Random write | 4 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.1413 | 0.1423 | +0.0010 (+0.72%) |
| Random write | 4 | 64 KiB | 2 | 2/2 | IOPS | 70668.4888 | 69745.0837 | -923.4051 (-1.31%) |
| Random write | 4 | 256 KiB | 2 | 2/2 | MiB/s | 6437.5208 | 6443.8621 | +6.3412 (+0.10%) |
| Random write | 4 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.3871 | 0.3953 | +0.0082 (+2.12%) |
| Random write | 4 | 256 KiB | 2 | 2/2 | IOPS | 25749.6500 | 25774.9483 | +25.2983 (+0.10%) |
| Random write | 4 | 1 MiB | 2 | 2/2 | MiB/s | 6509.0655 | 6505.5326 | -3.5329 (-0.05%) |
| Random write | 4 | 1 MiB | 2 | 2/2 | P99 (ms) | 1.2124 | 1.2124 | +0.0000 (+0.00%) |
| Random write | 4 | 1 MiB | 2 | 2/2 | IOPS | 6508.5322 | 6505.0660 | -3.4662 (-0.05%) |
| Random write | 8 | 4 KiB | 2 | 2/2 | MiB/s | 367.7876 | 367.1057 | -0.6819 (-0.19%) |
| Random write | 8 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.1946 | 0.1976 | +0.0031 (+1.58%) |
| Random write | 8 | 4 KiB | 2 | 2/2 | IOPS | 94152.6232 | 93978.0348 | -174.5884 (-0.19%) |
| Random write | 8 | 16 KiB | 2 | 2/2 | MiB/s | 1452.4803 | 1445.6125 | -6.8678 (-0.47%) |
| Random write | 8 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.2028 | 0.2089 | +0.0061 (+3.03%) |
| Random write | 8 | 16 KiB | 2 | 2/2 | IOPS | 92957.7028 | 92518.1988 | -439.5040 (-0.47%) |
| Random write | 8 | 64 KiB | 2 | 2/2 | MiB/s | 4693.7350 | 4665.6890 | -28.0460 (-0.60%) |
| Random write | 8 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.2560 | 0.2601 | +0.0041 (+1.60%) |
| Random write | 8 | 64 KiB | 2 | 2/2 | IOPS | 75098.7268 | 74649.9900 | -448.7368 (-0.60%) |
| Random write | 8 | 256 KiB | 2 | 2/2 | MiB/s | 6463.0191 | 6463.9941 | +0.9749 (+0.02%) |
| Random write | 8 | 256 KiB | 2 | 2/2 | P99 (ms) | 0.7373 | 0.7291 | -0.0082 (-1.11%) |
| Random write | 8 | 256 KiB | 2 | 2/2 | IOPS | 25851.0766 | 25854.9430 | +3.8664 (+0.01%) |
| Random write | 8 | 1 MiB | 2 | 2/2 | MiB/s | 6502.1662 | 6503.1495 | +0.9833 (+0.02%) |
| Random write | 8 | 1 MiB | 2 | 2/2 | P99 (ms) | 2.4740 | 2.4576 | -0.0164 (-0.66%) |
| Random write | 8 | 1 MiB | 2 | 2/2 | IOPS | 6501.1664 | 6502.1830 | +1.0166 (+0.02%) |
| Random write | 16 | 4 KiB | 2 | 2/2 | MiB/s | 369.4237 | 380.2680 | +10.8443 (+2.94%) |
| Random write | 16 | 4 KiB | 2 | 2/2 | P99 (ms) | 0.4116 | 0.3912 | -0.0205 (-4.98%) |
| Random write | 16 | 4 KiB | 2 | 2/2 | IOPS | 94570.3620 | 97346.5436 | +2776.1816 (+2.94%) |
| Random write | 16 | 16 KiB | 2 | 2/2 | MiB/s | 1557.5238 | 1554.7318 | -2.7920 (-0.18%) |
| Random write | 16 | 16 KiB | 2 | 2/2 | P99 (ms) | 0.3502 | 0.3502 | +0.0000 (+0.00%) |
| Random write | 16 | 16 KiB | 2 | 2/2 | IOPS | 99679.4547 | 99500.7333 | -178.7214 (-0.18%) |
| Random write | 16 | 64 KiB | 2 | 2/2 | MiB/s | 5854.4993 | 5644.2737 | -210.2256 (-3.59%) |
| Random write | 16 | 64 KiB | 2 | 2/2 | P99 (ms) | 0.4014 | 0.4198 | +0.0184 (+4.59%) |
| Random write | 16 | 64 KiB | 2 | 2/2 | IOPS | 93669.8553 | 90306.2796 | -3363.5758 (-3.59%) |
| Random write | 16 | 256 KiB | 2 | 2/2 | MiB/s | 6471.8204 | 6475.7608 | +3.9403 (+0.06%) |
| Random write | 16 | 256 KiB | 2 | 2/2 | P99 (ms) | 1.4336 | 1.4336 | +0.0000 (+0.00%) |
| Random write | 16 | 256 KiB | 2 | 2/2 | IOPS | 25885.2486 | 25900.9766 | +15.7280 (+0.06%) |
| Random write | 16 | 1 MiB | 2 | 2/2 | MiB/s | 6477.2409 | 6474.3086 | -2.9324 (-0.05%) |
| Random write | 16 | 1 MiB | 2 | 2/2 | P99 (ms) | 4.9480 | 4.9480 | +0.0000 (+0.00%) |
| Random write | 16 | 1 MiB | 2 | 2/2 | IOPS | 6475.1749 | 6472.2093 | -2.9657 (-0.05%) |
| Sequential read | 1 | 4 KiB | 4 | 2/2 | MiB/s | 234.2199 | 231.9584 | -2.2615 (-0.97%) |
| Sequential read | 1 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.0788 | 0.0794 | +0.0005 (+0.65%) |
| Sequential read | 1 | 4 KiB | 4 | 2/2 | IOPS | 59960.2360 | 59381.2839 | -578.9521 (-0.97%) |
| Sequential read | 1 | 16 KiB | 4 | 2/2 | MiB/s | 927.2491 | 891.3140 | -35.9351 (-3.88%) |
| Sequential read | 1 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.0814 | 0.0829 | +0.0015 (+1.89%) |
| Sequential read | 1 | 16 KiB | 4 | 2/2 | IOPS | 59343.9104 | 57043.9971 | -2299.9133 (-3.88%) |
| Sequential read | 1 | 64 KiB | 4 | 2/2 | MiB/s | 2896.6902 | 2855.1576 | -41.5326 (-1.43%) |
| Sequential read | 1 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.0942 | 0.0957 | +0.0015 (+1.63%) |
| Sequential read | 1 | 64 KiB | 4 | 2/2 | IOPS | 46346.9435 | 45682.3878 | -664.5557 (-1.43%) |
| Sequential read | 1 | 256 KiB | 4 | 2/2 | MiB/s | 5490.7839 | 5463.8191 | -26.9649 (-0.49%) |
| Sequential read | 1 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.2396 | 0.2294 | -0.0102 (-4.27%) |
| Sequential read | 1 | 256 KiB | 4 | 2/2 | IOPS | 21963.0691 | 21855.2430 | -107.8261 (-0.49%) |
| Sequential read | 1 | 1 MiB | 4 | 2/2 | MiB/s | 5717.5855 | 5717.7855 | +0.2000 (+0.00%) |
| Sequential read | 1 | 1 MiB | 4 | 2/2 | P99 (ms) | 0.6062 | 0.5939 | -0.0123 (-2.03%) |
| Sequential read | 1 | 1 MiB | 4 | 2/2 | IOPS | 5717.5188 | 5717.7188 | +0.2000 (+0.00%) |
| Sequential read | 2 | 4 KiB | 4 | 2/2 | MiB/s | 308.8195 | 306.3453 | -2.4742 (-0.80%) |
| Sequential read | 2 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.1224 | 0.1229 | +0.0005 (+0.42%) |
| Sequential read | 2 | 4 KiB | 4 | 2/2 | IOPS | 79057.4295 | 78423.9717 | -633.4578 (-0.80%) |
| Sequential read | 2 | 16 KiB | 4 | 2/2 | MiB/s | 1197.3094 | 1170.2355 | -27.0738 (-2.26%) |
| Sequential read | 2 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.1244 | 0.1270 | +0.0026 (+2.06%) |
| Sequential read | 2 | 16 KiB | 4 | 2/2 | IOPS | 76627.4662 | 74894.6737 | -1732.7926 (-2.26%) |
| Sequential read | 2 | 64 KiB | 4 | 2/2 | MiB/s | 4272.7651 | 4260.6800 | -12.0851 (-0.28%) |
| Sequential read | 2 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.1362 | 0.1382 | +0.0020 (+1.50%) |
| Sequential read | 2 | 64 KiB | 4 | 2/2 | IOPS | 68363.8757 | 68170.5469 | -193.3288 (-0.28%) |
| Sequential read | 2 | 256 KiB | 4 | 2/2 | MiB/s | 5536.1309 | 5532.1145 | -4.0164 (-0.07%) |
| Sequential read | 2 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.6963 | 0.7045 | +0.0082 (+1.18%) |
| Sequential read | 2 | 256 KiB | 4 | 2/2 | IOPS | 22144.1904 | 22128.0248 | -16.1656 (-0.07%) |
| Sequential read | 2 | 1 MiB | 4 | 2/2 | MiB/s | 5715.0047 | 5715.9045 | +0.8999 (+0.02%) |
| Sequential read | 2 | 1 MiB | 4 | 2/2 | P99 (ms) | 1.6384 | 1.6302 | -0.0082 (-0.50%) |
| Sequential read | 2 | 1 MiB | 4 | 2/2 | IOPS | 5714.6714 | 5715.6379 | +0.9665 (+0.02%) |
| Sequential read | 4 | 4 KiB | 4 | 2/2 | MiB/s | 388.6824 | 388.4429 | -0.2396 (-0.06%) |
| Sequential read | 4 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.1997 | 0.2007 | +0.0010 (+0.51%) |
| Sequential read | 4 | 4 KiB | 4 | 2/2 | IOPS | 99501.7331 | 99440.4706 | -61.2625 (-0.06%) |
| Sequential read | 4 | 16 KiB | 4 | 2/2 | MiB/s | 1567.9974 | 1555.7554 | -12.2420 (-0.78%) |
| Sequential read | 4 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.1925 | 0.1966 | +0.0041 (+2.13%) |
| Sequential read | 4 | 16 KiB | 4 | 2/2 | IOPS | 100350.9350 | 99567.3442 | -783.5908 (-0.78%) |
| Sequential read | 4 | 64 KiB | 4 | 2/2 | MiB/s | 5568.7971 | 5570.5931 | +1.7960 (+0.03%) |
| Sequential read | 4 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.2150 | 0.2140 | -0.0010 (-0.48%) |
| Sequential read | 4 | 64 KiB | 4 | 2/2 | IOPS | 89099.8534 | 89128.5890 | +28.7357 (+0.03%) |
| Sequential read | 4 | 256 KiB | 4 | 2/2 | MiB/s | 5718.6104 | 5718.2938 | -0.3166 (-0.01%) |
| Sequential read | 4 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.7741 | 0.7414 | -0.0328 (-4.23%) |
| Sequential read | 4 | 256 KiB | 4 | 2/2 | IOPS | 22873.5418 | 22872.3752 | -1.1666 (-0.01%) |
| Sequential read | 4 | 1 MiB | 4 | 2/2 | MiB/s | 5715.3569 | 5715.4569 | +0.1000 (+0.00%) |
| Sequential read | 4 | 1 MiB | 4 | 2/2 | P99 (ms) | 2.7525 | 2.7525 | +0.0000 (+0.00%) |
| Sequential read | 4 | 1 MiB | 4 | 2/2 | IOPS | 5714.4571 | 5714.6237 | +0.1666 (+0.00%) |
| Sequential read | 8 | 4 KiB | 4 | 2/2 | MiB/s | 463.2126 | 462.6052 | -0.6074 (-0.13%) |
| Sequential read | 8 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.3379 | 0.3379 | +0.0000 (+0.00%) |
| Sequential read | 8 | 4 KiB | 4 | 2/2 | IOPS | 118580.4383 | 118424.9433 | -155.4949 (-0.13%) |
| Sequential read | 8 | 16 KiB | 4 | 2/2 | MiB/s | 1773.5088 | 1776.0046 | +2.4958 (+0.14%) |
| Sequential read | 8 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.3256 | 0.3256 | +0.0000 (+0.00%) |
| Sequential read | 8 | 16 KiB | 4 | 2/2 | IOPS | 113502.5665 | 113662.1961 | +159.6296 (+0.14%) |
| Sequential read | 8 | 64 KiB | 4 | 2/2 | MiB/s | 5690.7977 | 5690.4873 | -0.3104 (-0.01%) |
| Sequential read | 8 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.3973 | 0.3953 | -0.0020 (-0.52%) |
| Sequential read | 8 | 64 KiB | 4 | 2/2 | IOPS | 91050.7966 | 91045.7303 | -5.0663 (-0.01%) |
| Sequential read | 8 | 256 KiB | 4 | 2/2 | MiB/s | 5716.0712 | 5716.1129 | +0.0417 (+0.00%) |
| Sequential read | 8 | 256 KiB | 4 | 2/2 | P99 (ms) | 1.4828 | 1.4746 | -0.0082 (-0.55%) |
| Sequential read | 8 | 256 KiB | 4 | 2/2 | IOPS | 22862.3517 | 22862.4183 | +0.0667 (+0.00%) |
| Sequential read | 8 | 1 MiB | 4 | 2/2 | MiB/s | 5715.3139 | 5715.4472 | +0.1333 (+0.00%) |
| Sequential read | 8 | 1 MiB | 4 | 2/2 | P99 (ms) | 5.5378 | 5.5378 | +0.0000 (+0.00%) |
| Sequential read | 8 | 1 MiB | 4 | 2/2 | IOPS | 5713.3813 | 5713.5146 | +0.1333 (+0.00%) |
| Sequential read | 16 | 4 KiB | 4 | 2/2 | MiB/s | 476.1404 | 475.3709 | -0.7695 (-0.16%) |
| Sequential read | 16 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.6021 | 0.6062 | +0.0041 (+0.68%) |
| Sequential read | 16 | 4 KiB | 4 | 2/2 | IOPS | 121887.8075 | 121690.8206 | -196.9869 (-0.16%) |
| Sequential read | 16 | 16 KiB | 4 | 2/2 | MiB/s | 1853.1718 | 1852.1833 | -0.9885 (-0.05%) |
| Sequential read | 16 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.6472 | 0.6513 | +0.0041 (+0.63%) |
| Sequential read | 16 | 16 KiB | 4 | 2/2 | IOPS | 118598.8267 | 118535.6286 | -63.1982 (-0.05%) |
| Sequential read | 16 | 64 KiB | 4 | 2/2 | MiB/s | 5690.8394 | 5690.8373 | -0.0021 (-0.00%) |
| Sequential read | 16 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.7496 | 0.7496 | +0.0000 (+0.00%) |
| Sequential read | 16 | 64 KiB | 4 | 2/2 | IOPS | 91049.3634 | 91049.1967 | -0.1667 (-0.00%) |
| Sequential read | 16 | 256 KiB | 4 | 2/2 | MiB/s | 5715.5652 | 5715.5985 | +0.0333 (+0.00%) |
| Sequential read | 16 | 256 KiB | 4 | 2/2 | P99 (ms) | 3.0310 | 3.0474 | +0.0164 (+0.54%) |
| Sequential read | 16 | 256 KiB | 4 | 2/2 | IOPS | 22858.1284 | 22858.3283 | +0.2000 (+0.00%) |
| Sequential read | 16 | 1 MiB | 4 | 2/2 | MiB/s | 5714.7520 | 5714.9281 | +0.1760 (+0.00%) |
| Sequential read | 16 | 1 MiB | 4 | 2/2 | P99 (ms) | 11.2067 | 11.2067 | +0.0000 (+0.00%) |
| Sequential read | 16 | 1 MiB | 4 | 2/2 | IOPS | 5710.7218 | 5710.8979 | +0.1762 (+0.00%) |
| Sequential write | 1 | 4 KiB | 4 | 2/2 | MiB/s | 222.1828 | 211.4953 | -10.6875 (-4.81%) |
| Sequential write | 1 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.0732 | 0.0748 | +0.0015 (+2.10%) |
| Sequential write | 1 | 4 KiB | 4 | 2/2 | IOPS | 56878.7747 | 54142.6988 | -2736.0760 (-4.81%) |
| Sequential write | 1 | 16 KiB | 4 | 2/2 | MiB/s | 887.6929 | 898.5359 | +10.8430 (+1.22%) |
| Sequential write | 1 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.0799 | 0.0809 | +0.0010 (+1.28%) |
| Sequential write | 1 | 16 KiB | 4 | 2/2 | IOPS | 56812.2459 | 57506.1996 | +693.9537 (+1.22%) |
| Sequential write | 1 | 64 KiB | 4 | 2/2 | MiB/s | 3141.4947 | 3029.2799 | -112.2149 (-3.57%) |
| Sequential write | 1 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.0891 | 0.0906 | +0.0015 (+1.72%) |
| Sequential write | 1 | 64 KiB | 4 | 2/2 | IOPS | 50263.8491 | 48468.4114 | -1795.4377 (-3.57%) |
| Sequential write | 1 | 256 KiB | 4 | 2/2 | MiB/s | 5443.8537 | 5371.6252 | -72.2285 (-1.33%) |
| Sequential write | 1 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.2048 | 0.2079 | +0.0031 (+1.50%) |
| Sequential write | 1 | 256 KiB | 4 | 2/2 | IOPS | 21775.2816 | 21486.4676 | -288.8141 (-1.33%) |
| Sequential write | 1 | 1 MiB | 4 | 2/2 | MiB/s | 6480.6013 | 6472.9351 | -7.6662 (-0.12%) |
| Sequential write | 1 | 1 MiB | 4 | 2/2 | P99 (ms) | 0.6226 | 0.6308 | +0.0082 (+1.32%) |
| Sequential write | 1 | 1 MiB | 4 | 2/2 | IOPS | 6480.5680 | 6472.7685 | -7.7995 (-0.12%) |
| Sequential write | 2 | 4 KiB | 4 | 2/2 | MiB/s | 328.2828 | 327.7439 | -0.5389 (-0.16%) |
| Sequential write | 2 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.1126 | 0.1111 | -0.0015 (-1.36%) |
| Sequential write | 2 | 4 KiB | 4 | 2/2 | IOPS | 84040.0973 | 83902.1399 | -137.9575 (-0.16%) |
| Sequential write | 2 | 16 KiB | 4 | 2/2 | MiB/s | 1272.0863 | 1272.9731 | +0.8869 (+0.07%) |
| Sequential write | 2 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.1188 | 0.1183 | -0.0005 (-0.43%) |
| Sequential write | 2 | 16 KiB | 4 | 2/2 | IOPS | 81413.1207 | 81469.8816 | +56.7608 (+0.07%) |
| Sequential write | 2 | 64 KiB | 4 | 2/2 | MiB/s | 4362.8696 | 4362.9247 | +0.0552 (+0.00%) |
| Sequential write | 2 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.1362 | 0.1362 | +0.0000 (+0.00%) |
| Sequential write | 2 | 64 KiB | 4 | 2/2 | IOPS | 69805.5463 | 69806.4621 | +0.9158 (+0.00%) |
| Sequential write | 2 | 256 KiB | 4 | 2/2 | MiB/s | 6333.1778 | 6352.3682 | +19.1904 (+0.30%) |
| Sequential write | 2 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.5417 | 0.5151 | -0.0266 (-4.91%) |
| Sequential write | 2 | 256 KiB | 4 | 2/2 | IOPS | 25332.3445 | 25409.1394 | +76.7949 (+0.30%) |
| Sequential write | 2 | 1 MiB | 4 | 2/2 | MiB/s | 6520.3483 | 6530.9469 | +10.5986 (+0.16%) |
| Sequential write | 2 | 1 MiB | 4 | 2/2 | P99 (ms) | 1.3107 | 1.3025 | -0.0082 (-0.62%) |
| Sequential write | 2 | 1 MiB | 4 | 2/2 | IOPS | 6519.9816 | 6530.5803 | +10.5986 (+0.16%) |
| Sequential write | 4 | 4 KiB | 4 | 2/2 | MiB/s | 388.8456 | 389.0057 | +0.1601 (+0.04%) |
| Sequential write | 4 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.1772 | 0.1772 | +0.0000 (+0.00%) |
| Sequential write | 4 | 4 KiB | 4 | 2/2 | IOPS | 99543.5304 | 99584.4944 | +40.9639 (+0.04%) |
| Sequential write | 4 | 16 KiB | 4 | 2/2 | MiB/s | 1515.6047 | 1515.5250 | -0.0797 (-0.01%) |
| Sequential write | 4 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.1812 | 0.1823 | +0.0010 (+0.56%) |
| Sequential write | 4 | 16 KiB | 4 | 2/2 | IOPS | 96997.8001 | 96992.6676 | -5.1325 (-0.01%) |
| Sequential write | 4 | 64 KiB | 4 | 2/2 | MiB/s | 5425.5820 | 5428.4112 | +2.8291 (+0.05%) |
| Sequential write | 4 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.2202 | 0.2202 | +0.0000 (+0.00%) |
| Sequential write | 4 | 64 KiB | 4 | 2/2 | IOPS | 86808.3794 | 86853.7124 | +45.3330 (+0.05%) |
| Sequential write | 4 | 256 KiB | 4 | 2/2 | MiB/s | 6527.1232 | 6525.9149 | -1.2083 (-0.02%) |
| Sequential write | 4 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.7045 | 0.7250 | +0.0205 (+2.91%) |
| Sequential write | 4 | 256 KiB | 4 | 2/2 | IOPS | 26107.5595 | 26102.7598 | -4.7997 (-0.02%) |
| Sequential write | 4 | 1 MiB | 4 | 2/2 | MiB/s | 6525.2283 | 6523.2953 | -1.9329 (-0.03%) |
| Sequential write | 4 | 1 MiB | 4 | 2/2 | P99 (ms) | 2.4248 | 2.4248 | +0.0000 (+0.00%) |
| Sequential write | 4 | 1 MiB | 4 | 2/2 | IOPS | 6524.3618 | 6522.4622 | -1.8996 (-0.03%) |
| Sequential write | 8 | 4 KiB | 4 | 2/2 | MiB/s | 414.2685 | 415.2846 | +1.0162 (+0.25%) |
| Sequential write | 8 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.3215 | 0.3215 | +0.0000 (+0.00%) |
| Sequential write | 8 | 4 KiB | 4 | 2/2 | IOPS | 106050.7966 | 106310.9018 | +260.1052 (+0.25%) |
| Sequential write | 8 | 16 KiB | 4 | 2/2 | MiB/s | 1607.7897 | 1610.7702 | +2.9805 (+0.19%) |
| Sequential write | 8 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.3338 | 0.3338 | +0.0000 (+0.00%) |
| Sequential write | 8 | 16 KiB | 4 | 2/2 | IOPS | 102896.4736 | 103087.3246 | +190.8510 (+0.19%) |
| Sequential write | 8 | 64 KiB | 4 | 2/2 | MiB/s | 5801.5820 | 5802.5173 | +0.9354 (+0.02%) |
| Sequential write | 8 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.4157 | 0.4198 | +0.0041 (+0.99%) |
| Sequential write | 8 | 64 KiB | 4 | 2/2 | IOPS | 92823.2784 | 92838.3441 | +15.0657 (+0.02%) |
| Sequential write | 8 | 256 KiB | 4 | 2/2 | MiB/s | 6525.7132 | 6525.4225 | -0.2907 (-0.00%) |
| Sequential write | 8 | 256 KiB | 4 | 2/2 | P99 (ms) | 1.3107 | 1.3353 | +0.0246 (+1.88%) |
| Sequential write | 8 | 256 KiB | 4 | 2/2 | IOPS | 26100.9199 | 26099.6568 | -1.2630 (-0.00%) |
| Sequential write | 8 | 1 MiB | 4 | 2/2 | MiB/s | 6491.0363 | 6490.0700 | -0.9663 (-0.01%) |
| Sequential write | 8 | 1 MiB | 4 | 2/2 | P99 (ms) | 4.9480 | 4.8824 | -0.0655 (-1.32%) |
| Sequential write | 8 | 1 MiB | 4 | 2/2 | IOPS | 6489.0703 | 6488.1373 | -0.9330 (-0.01%) |
| Sequential write | 16 | 4 KiB | 4 | 2/2 | MiB/s | 422.6406 | 422.3838 | -0.2568 (-0.06%) |
| Sequential write | 16 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.6185 | 0.6267 | +0.0082 (+1.32%) |
| Sequential write | 16 | 4 KiB | 4 | 2/2 | IOPS | 108191.8539 | 108126.2211 | -65.6328 (-0.06%) |
| Sequential write | 16 | 16 KiB | 4 | 2/2 | MiB/s | 1635.9041 | 1635.7659 | -0.1382 (-0.01%) |
| Sequential write | 16 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.6472 | 0.6472 | +0.0000 (+0.00%) |
| Sequential write | 16 | 16 KiB | 4 | 2/2 | IOPS | 104693.7972 | 104684.7877 | -9.0095 (-0.01%) |
| Sequential write | 16 | 64 KiB | 4 | 2/2 | MiB/s | 5909.1800 | 5910.6601 | +1.4802 (+0.03%) |
| Sequential write | 16 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.7660 | 0.7741 | +0.0082 (+1.07%) |
| Sequential write | 16 | 64 KiB | 4 | 2/2 | IOPS | 94542.7799 | 94566.4956 | +23.7157 (+0.03%) |
| Sequential write | 16 | 256 KiB | 4 | 2/2 | MiB/s | 6517.8964 | 6515.5636 | -2.3329 (-0.04%) |
| Sequential write | 16 | 256 KiB | 4 | 2/2 | P99 (ms) | 2.5887 | 2.6378 | +0.0492 (+1.90%) |
| Sequential write | 16 | 256 KiB | 4 | 2/2 | IOPS | 26067.4532 | 26058.0551 | -9.3981 (-0.04%) |
| Sequential write | 16 | 1 MiB | 4 | 2/2 | MiB/s | 6384.4770 | 6384.1772 | -0.2998 (-0.00%) |
| Sequential write | 16 | 1 MiB | 4 | 2/2 | P99 (ms) | 10.0270 | 10.0270 | +0.0000 (+0.00%) |
| Sequential write | 16 | 1 MiB | 4 | 2/2 | IOPS | 6380.3797 | 6380.1133 | -0.2665 (-0.00%) |
| Random read | 1 | 4 KiB | 4 | 2/2 | MiB/s | 219.6992 | 230.0063 | +10.3071 (+4.69%) |
| Random read | 1 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.0840 | 0.0819 | -0.0020 (-2.44%) |
| Random read | 1 | 4 KiB | 4 | 2/2 | IOPS | 56242.9676 | 58881.5412 | +2638.5736 (+4.69%) |
| Random read | 1 | 16 KiB | 4 | 2/2 | MiB/s | 836.4146 | 855.0936 | +18.6790 (+2.23%) |
| Random read | 1 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.0876 | 0.0870 | -0.0005 (-0.58%) |
| Random read | 1 | 16 KiB | 4 | 2/2 | IOPS | 53530.3980 | 54725.9890 | +1195.5910 (+2.23%) |
| Random read | 1 | 64 KiB | 4 | 2/2 | MiB/s | 3147.1214 | 3113.4883 | -33.6332 (-1.07%) |
| Random read | 1 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.0906 | 0.0906 | +0.0000 (+0.00%) |
| Random read | 1 | 64 KiB | 4 | 2/2 | IOPS | 50353.9431 | 49815.6790 | -538.2641 (-1.07%) |
| Random read | 1 | 256 KiB | 4 | 2/2 | MiB/s | 5540.9723 | 5538.5296 | -2.4427 (-0.04%) |
| Random read | 1 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.2058 | 0.1956 | -0.0102 (-4.98%) |
| Random read | 1 | 256 KiB | 4 | 2/2 | IOPS | 22163.7891 | 22154.0184 | -9.7707 (-0.04%) |
| Random read | 1 | 1 MiB | 4 | 2/2 | MiB/s | 5717.3188 | 5718.1855 | +0.8666 (+0.02%) |
| Random read | 1 | 1 MiB | 4 | 2/2 | P99 (ms) | 0.6021 | 0.6021 | +0.0000 (+0.00%) |
| Random read | 1 | 1 MiB | 4 | 2/2 | IOPS | 5717.2189 | 5718.1188 | +0.8999 (+0.02%) |
| Random read | 2 | 4 KiB | 4 | 2/2 | MiB/s | 309.7892 | 306.9203 | -2.8690 (-0.93%) |
| Random read | 2 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.1280 | 0.1285 | +0.0005 (+0.40%) |
| Random read | 2 | 4 KiB | 4 | 2/2 | IOPS | 79305.6130 | 78571.1194 | -734.4936 (-0.93%) |
| Random read | 2 | 16 KiB | 4 | 2/2 | MiB/s | 1131.8541 | 1109.7526 | -22.1016 (-1.95%) |
| Random read | 2 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.1341 | 0.1362 | +0.0020 (+1.53%) |
| Random read | 2 | 16 KiB | 4 | 2/2 | IOPS | 72438.3988 | 71023.7651 | -1414.6338 (-1.95%) |
| Random read | 2 | 64 KiB | 4 | 2/2 | MiB/s | 4261.3805 | 4232.2345 | -29.1460 (-0.68%) |
| Random read | 2 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.1382 | 0.1393 | +0.0010 (+0.74%) |
| Random read | 2 | 64 KiB | 4 | 2/2 | IOPS | 68181.6879 | 67715.3523 | -466.3356 (-0.68%) |
| Random read | 2 | 256 KiB | 4 | 2/2 | MiB/s | 5687.2375 | 5673.1801 | -14.0574 (-0.25%) |
| Random read | 2 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.4608 | 0.4690 | +0.0082 (+1.78%) |
| Random read | 2 | 256 KiB | 4 | 2/2 | IOPS | 22748.6168 | 22692.2872 | -56.3296 (-0.25%) |
| Random read | 2 | 1 MiB | 4 | 2/2 | MiB/s | 5716.4617 | 5715.4379 | -1.0238 (-0.02%) |
| Random read | 2 | 1 MiB | 4 | 2/2 | P99 (ms) | 1.3926 | 1.4090 | +0.0164 (+1.18%) |
| Random read | 2 | 1 MiB | 4 | 2/2 | IOPS | 5716.1284 | 5715.1047 | -1.0238 (-0.02%) |
| Random read | 4 | 4 KiB | 4 | 2/2 | MiB/s | 384.9381 | 384.6468 | -0.2914 (-0.08%) |
| Random read | 4 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.2079 | 0.2089 | +0.0010 (+0.49%) |
| Random read | 4 | 4 KiB | 4 | 2/2 | IOPS | 98543.2638 | 98468.6688 | -74.5950 (-0.08%) |
| Random read | 4 | 16 KiB | 4 | 2/2 | MiB/s | 1470.5425 | 1464.4112 | -6.1313 (-0.42%) |
| Random read | 4 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.2161 | 0.2181 | +0.0020 (+0.95%) |
| Random read | 4 | 16 KiB | 4 | 2/2 | IOPS | 94113.7559 | 93721.2852 | -392.4706 (-0.42%) |
| Random read | 4 | 64 KiB | 4 | 2/2 | MiB/s | 5565.0957 | 5552.5944 | -12.5012 (-0.22%) |
| Random read | 4 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.2202 | 0.2202 | +0.0000 (+0.00%) |
| Random read | 4 | 64 KiB | 4 | 2/2 | IOPS | 89040.5973 | 88840.6106 | -199.9867 (-0.22%) |
| Random read | 4 | 256 KiB | 4 | 2/2 | MiB/s | 5718.4688 | 5718.6021 | +0.1333 (+0.00%) |
| Random read | 4 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.7537 | 0.7250 | -0.0287 (-3.80%) |
| Random read | 4 | 256 KiB | 4 | 2/2 | IOPS | 22873.0085 | 22873.5418 | +0.5333 (+0.00%) |
| Random read | 4 | 1 MiB | 4 | 2/2 | MiB/s | 5715.3236 | 5715.2236 | -0.1000 (-0.00%) |
| Random read | 4 | 1 MiB | 4 | 2/2 | P99 (ms) | 2.7525 | 2.7361 | -0.0164 (-0.60%) |
| Random read | 4 | 1 MiB | 4 | 2/2 | IOPS | 5714.4238 | 5714.3905 | -0.0333 (-0.00%) |
| Random read | 8 | 4 KiB | 4 | 2/2 | MiB/s | 424.1750 | 425.0422 | +0.8673 (+0.20%) |
| Random read | 8 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.3707 | 0.3707 | +0.0000 (+0.00%) |
| Random read | 8 | 4 KiB | 4 | 2/2 | IOPS | 108586.8884 | 108808.8461 | +221.9577 (+0.20%) |
| Random read | 8 | 16 KiB | 4 | 2/2 | MiB/s | 1666.9290 | 1666.2571 | -0.6718 (-0.04%) |
| Random read | 8 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.3625 | 0.3625 | +0.0000 (+0.00%) |
| Random read | 8 | 16 KiB | 4 | 2/2 | IOPS | 106681.4212 | 106638.4908 | -42.9305 (-0.04%) |
| Random read | 8 | 64 KiB | 4 | 2/2 | MiB/s | 5690.6602 | 5689.2415 | -1.4187 (-0.02%) |
| Random read | 8 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.4035 | 0.4055 | +0.0020 (+0.51%) |
| Random read | 8 | 64 KiB | 4 | 2/2 | IOPS | 91048.5301 | 91025.7983 | -22.7318 (-0.02%) |
| Random read | 8 | 256 KiB | 4 | 2/2 | MiB/s | 5716.5461 | 5715.4879 | -1.0582 (-0.02%) |
| Random read | 8 | 256 KiB | 4 | 2/2 | P99 (ms) | 1.4500 | 1.4500 | +0.0000 (+0.00%) |
| Random read | 8 | 256 KiB | 4 | 2/2 | IOPS | 22864.2181 | 22860.0187 | -4.1994 (-0.02%) |
| Random read | 8 | 1 MiB | 4 | 2/2 | MiB/s | 5714.9807 | 5715.2139 | +0.2332 (+0.00%) |
| Random read | 8 | 1 MiB | 4 | 2/2 | P99 (ms) | 5.5378 | 5.5378 | +0.0000 (+0.00%) |
| Random read | 8 | 1 MiB | 4 | 2/2 | IOPS | 5713.0481 | 5713.3147 | +0.2666 (+0.00%) |
| Random read | 16 | 4 KiB | 4 | 2/2 | MiB/s | 438.4610 | 438.5946 | +0.1335 (+0.03%) |
| Random read | 16 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.6922 | 0.6922 | +0.0000 (+0.00%) |
| Random read | 16 | 4 KiB | 4 | 2/2 | IOPS | 112241.8172 | 112276.0391 | +34.2218 (+0.03%) |
| Random read | 16 | 16 KiB | 4 | 2/2 | MiB/s | 1739.2673 | 1739.1361 | -0.1311 (-0.01%) |
| Random read | 16 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.7332 | 0.7414 | +0.0082 (+1.12%) |
| Random read | 16 | 16 KiB | 4 | 2/2 | IOPS | 111309.0064 | 111300.6133 | -8.3932 (-0.01%) |
| Random read | 16 | 64 KiB | 4 | 2/2 | MiB/s | 5691.3977 | 5691.4956 | +0.0979 (+0.00%) |
| Random read | 16 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.7578 | 0.7578 | +0.0000 (+0.00%) |
| Random read | 16 | 64 KiB | 4 | 2/2 | IOPS | 91058.1628 | 91059.7960 | +1.6332 (+0.00%) |
| Random read | 16 | 256 KiB | 4 | 2/2 | MiB/s | 5716.0485 | 5716.1068 | +0.0583 (+0.00%) |
| Random read | 16 | 256 KiB | 4 | 2/2 | P99 (ms) | 2.8672 | 2.8836 | +0.0164 (+0.57%) |
| Random read | 16 | 256 KiB | 4 | 2/2 | IOPS | 22860.0946 | 22860.3279 | +0.2333 (+0.00%) |
| Random read | 16 | 1 MiB | 4 | 2/2 | MiB/s | 5714.6854 | 5714.1192 | -0.5663 (-0.01%) |
| Random read | 16 | 1 MiB | 4 | 2/2 | P99 (ms) | 11.2067 | 11.2722 | +0.0655 (+0.58%) |
| Random read | 16 | 1 MiB | 4 | 2/2 | IOPS | 5710.6219 | 5710.0223 | -0.5996 (-0.01%) |
| Random write | 1 | 4 KiB | 4 | 2/2 | MiB/s | 214.9902 | 217.6967 | +2.7065 (+1.26%) |
| Random write | 1 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.0876 | 0.0860 | -0.0015 (-1.75%) |
| Random write | 1 | 4 KiB | 4 | 2/2 | IOPS | 55037.3590 | 55730.2846 | +692.9256 (+1.26%) |
| Random write | 1 | 16 KiB | 4 | 2/2 | MiB/s | 825.0221 | 831.4847 | +6.4626 (+0.78%) |
| Random write | 1 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.0886 | 0.0876 | -0.0010 (-1.16%) |
| Random write | 1 | 16 KiB | 4 | 2/2 | IOPS | 52801.3466 | 53215.0190 | +413.6724 (+0.78%) |
| Random write | 1 | 64 KiB | 4 | 2/2 | MiB/s | 3058.3732 | 3071.4432 | +13.0700 (+0.43%) |
| Random write | 1 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.0906 | 0.0906 | +0.0000 (+0.00%) |
| Random write | 1 | 64 KiB | 4 | 2/2 | IOPS | 48933.9377 | 49142.9905 | +209.0527 (+0.43%) |
| Random write | 1 | 256 KiB | 4 | 2/2 | MiB/s | 5594.7937 | 5532.8561 | -61.9375 (-1.11%) |
| Random write | 1 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.1772 | 0.1751 | -0.0020 (-1.16%) |
| Random write | 1 | 256 KiB | 4 | 2/2 | IOPS | 22379.1747 | 22131.3579 | -247.8168 (-1.11%) |
| Random write | 1 | 1 MiB | 4 | 2/2 | MiB/s | 6532.0979 | 6534.6310 | +2.5332 (+0.04%) |
| Random write | 1 | 1 MiB | 4 | 2/2 | P99 (ms) | 0.5530 | 0.5366 | -0.0164 (-2.96%) |
| Random write | 1 | 1 MiB | 4 | 2/2 | IOPS | 6532.0312 | 6534.4644 | +2.4332 (+0.04%) |
| Random write | 2 | 4 KiB | 4 | 2/2 | MiB/s | 300.7858 | 300.9331 | +0.1473 (+0.05%) |
| Random write | 2 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.1275 | 0.1280 | +0.0005 (+0.40%) |
| Random write | 2 | 4 KiB | 4 | 2/2 | IOPS | 77000.7666 | 77038.3974 | +37.6308 (+0.05%) |
| Random write | 2 | 16 KiB | 4 | 2/2 | MiB/s | 1204.3210 | 1194.5448 | -9.7761 (-0.81%) |
| Random write | 2 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.1275 | 0.1280 | +0.0005 (+0.40%) |
| Random write | 2 | 16 KiB | 4 | 2/2 | IOPS | 77076.2744 | 76450.5366 | -625.7377 (-0.81%) |
| Random write | 2 | 64 KiB | 4 | 2/2 | MiB/s | 4355.9560 | 4350.0892 | -5.8669 (-0.13%) |
| Random write | 2 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.1362 | 0.1372 | +0.0010 (+0.75%) |
| Random write | 2 | 64 KiB | 4 | 2/2 | IOPS | 69694.8965 | 69601.0266 | -93.8699 (-0.13%) |
| Random write | 2 | 256 KiB | 4 | 2/2 | MiB/s | 6318.5038 | 6345.9404 | +27.4367 (+0.43%) |
| Random write | 2 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.5253 | 0.5120 | -0.0133 (-2.53%) |
| Random write | 2 | 256 KiB | 4 | 2/2 | IOPS | 25273.6818 | 25383.3284 | +109.6467 (+0.43%) |
| Random write | 2 | 1 MiB | 4 | 2/2 | MiB/s | 6535.0132 | 6534.7132 | -0.3000 (-0.00%) |
| Random write | 2 | 1 MiB | 4 | 2/2 | P99 (ms) | 1.1715 | 1.1551 | -0.0164 (-1.40%) |
| Random write | 2 | 1 MiB | 4 | 2/2 | IOPS | 6534.6465 | 6534.4132 | -0.2333 (-0.00%) |
| Random write | 4 | 4 KiB | 4 | 2/2 | MiB/s | 361.9281 | 360.1681 | -1.7600 (-0.49%) |
| Random write | 4 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.1946 | 0.1976 | +0.0031 (+1.58%) |
| Random write | 4 | 4 KiB | 4 | 2/2 | IOPS | 92652.7051 | 92202.0743 | -450.6309 (-0.49%) |
| Random write | 4 | 16 KiB | 4 | 2/2 | MiB/s | 1434.0435 | 1427.1292 | -6.9143 (-0.48%) |
| Random write | 4 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.1966 | 0.1997 | +0.0031 (+1.56%) |
| Random write | 4 | 16 KiB | 4 | 2/2 | IOPS | 91777.8815 | 91335.3329 | -442.5486 (-0.48%) |
| Random write | 4 | 64 KiB | 4 | 2/2 | MiB/s | 5395.4986 | 5405.6230 | +10.1243 (+0.19%) |
| Random write | 4 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.2222 | 0.2212 | -0.0010 (-0.46%) |
| Random write | 4 | 64 KiB | 4 | 2/2 | IOPS | 86327.1115 | 86489.0341 | +161.9225 (+0.19%) |
| Random write | 4 | 256 KiB | 4 | 2/2 | MiB/s | 6529.3814 | 6528.7814 | -0.6000 (-0.01%) |
| Random write | 4 | 256 KiB | 4 | 2/2 | P99 (ms) | 0.7168 | 0.7291 | +0.0123 (+1.71%) |
| Random write | 4 | 256 KiB | 4 | 2/2 | IOPS | 26116.6256 | 26114.2924 | -2.3332 (-0.01%) |
| Random write | 4 | 1 MiB | 4 | 2/2 | MiB/s | 6529.3941 | 6526.9121 | -2.4820 (-0.04%) |
| Random write | 4 | 1 MiB | 4 | 2/2 | P99 (ms) | 2.4084 | 2.4248 | +0.0164 (+0.68%) |
| Random write | 4 | 1 MiB | 4 | 2/2 | IOPS | 6528.4610 | 6526.0789 | -2.3821 (-0.04%) |
| Random write | 8 | 4 KiB | 4 | 2/2 | MiB/s | 383.1647 | 383.1104 | -0.0543 (-0.01%) |
| Random write | 8 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.3543 | 0.3543 | +0.0000 (+0.00%) |
| Random write | 8 | 4 KiB | 4 | 2/2 | IOPS | 98088.1608 | 98074.2284 | -13.9324 (-0.01%) |
| Random write | 8 | 16 KiB | 4 | 2/2 | MiB/s | 1518.4488 | 1514.3959 | -4.0528 (-0.27%) |
| Random write | 8 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.3543 | 0.3584 | +0.0041 (+1.16%) |
| Random write | 8 | 16 KiB | 4 | 2/2 | IOPS | 97178.7547 | 96919.2736 | -259.4811 (-0.27%) |
| Random write | 8 | 64 KiB | 4 | 2/2 | MiB/s | 5774.4905 | 5778.7356 | +4.2451 (+0.07%) |
| Random write | 8 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.4198 | 0.4198 | +0.0000 (+0.00%) |
| Random write | 8 | 64 KiB | 4 | 2/2 | IOPS | 92389.8480 | 92457.7362 | +67.8881 (+0.07%) |
| Random write | 8 | 256 KiB | 4 | 2/2 | MiB/s | 6528.9795 | 6528.2546 | -0.7249 (-0.01%) |
| Random write | 8 | 256 KiB | 4 | 2/2 | P99 (ms) | 1.3435 | 1.3107 | -0.0328 (-2.44%) |
| Random write | 8 | 256 KiB | 4 | 2/2 | IOPS | 26113.8848 | 26111.0185 | -2.8663 (-0.01%) |
| Random write | 8 | 1 MiB | 4 | 2/2 | MiB/s | 6494.9017 | 6494.6018 | -0.2999 (-0.00%) |
| Random write | 8 | 1 MiB | 4 | 2/2 | P99 (ms) | 4.8824 | 4.8824 | +0.0000 (+0.00%) |
| Random write | 8 | 1 MiB | 4 | 2/2 | IOPS | 6492.9690 | 6492.6691 | -0.2999 (-0.00%) |
| Random write | 16 | 4 KiB | 4 | 2/2 | MiB/s | 388.9651 | 389.1083 | +0.1432 (+0.04%) |
| Random write | 16 | 4 KiB | 4 | 2/2 | P99 (ms) | 0.6799 | 0.6758 | -0.0041 (-0.60%) |
| Random write | 16 | 4 KiB | 4 | 2/2 | IOPS | 99570.9619 | 99607.6928 | +36.7309 (+0.04%) |
| Random write | 16 | 16 KiB | 4 | 2/2 | MiB/s | 1539.6239 | 1539.8288 | +0.2050 (+0.01%) |
| Random write | 16 | 16 KiB | 4 | 2/2 | P99 (ms) | 0.6840 | 0.6922 | +0.0082 (+1.20%) |
| Random write | 16 | 16 KiB | 4 | 2/2 | IOPS | 98531.8624 | 98544.9464 | +13.0840 (+0.01%) |
| Random write | 16 | 64 KiB | 4 | 2/2 | MiB/s | 5881.1723 | 5878.9581 | -2.2142 (-0.04%) |
| Random write | 16 | 64 KiB | 4 | 2/2 | P99 (ms) | 0.7741 | 0.7741 | +0.0000 (+0.00%) |
| Random write | 16 | 64 KiB | 4 | 2/2 | IOPS | 94094.6240 | 94059.2960 | -35.3280 (-0.04%) |
| Random write | 16 | 256 KiB | 4 | 2/2 | MiB/s | 6520.1710 | 6522.5955 | +2.4245 (+0.04%) |
| Random write | 16 | 256 KiB | 4 | 2/2 | P99 (ms) | 2.6214 | 2.5723 | -0.0492 (-1.87%) |
| Random write | 16 | 256 KiB | 4 | 2/2 | IOPS | 26076.4847 | 26086.2161 | +9.7314 (+0.04%) |
| Random write | 16 | 1 MiB | 4 | 2/2 | MiB/s | 6387.9081 | 6387.5083 | -0.3997 (-0.01%) |
| Random write | 16 | 1 MiB | 4 | 2/2 | P99 (ms) | 10.0270 | 10.0270 | +0.0000 (+0.00%) |
| Random write | 16 | 1 MiB | 4 | 2/2 | IOPS | 6383.7775 | 6383.4111 | -0.3664 (-0.01%) |
| Sequential read | 1 | 4 KiB | 8 | 2/2 | MiB/s | 306.8839 | 298.4194 | -8.4645 (-2.76%) |
| Sequential read | 1 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.1203 | 0.1203 | +0.0000 (+0.00%) |
| Sequential read | 1 | 4 KiB | 8 | 2/2 | IOPS | 78562.2228 | 76395.2736 | -2166.9492 (-2.76%) |
| Sequential read | 1 | 16 KiB | 8 | 2/2 | MiB/s | 1180.4613 | 1148.5608 | -31.9006 (-2.70%) |
| Sequential read | 1 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.1188 | 0.1208 | +0.0020 (+1.72%) |
| Sequential read | 1 | 16 KiB | 8 | 2/2 | IOPS | 75549.3594 | 73507.6225 | -2041.7369 (-2.70%) |
| Sequential read | 1 | 64 KiB | 8 | 2/2 | MiB/s | 4238.2008 | 4190.6055 | -47.5952 (-1.12%) |
| Sequential read | 1 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.1321 | 0.1321 | +0.0000 (+0.00%) |
| Sequential read | 1 | 64 KiB | 8 | 2/2 | IOPS | 67810.9793 | 67049.4886 | -761.4906 (-1.12%) |
| Sequential read | 1 | 256 KiB | 8 | 2/2 | MiB/s | 5716.5106 | 5716.4522 | -0.0583 (-0.00%) |
| Sequential read | 1 | 256 KiB | 8 | 2/2 | P99 (ms) | 0.3523 | 0.3482 | -0.0041 (-1.16%) |
| Sequential read | 1 | 256 KiB | 8 | 2/2 | IOPS | 22866.0089 | 22865.7423 | -0.2666 (-0.00%) |
| Sequential read | 1 | 1 MiB | 8 | 2/2 | MiB/s | 5715.2046 | 5716.0045 | +0.7999 (+0.01%) |
| Sequential read | 1 | 1 MiB | 8 | 2/2 | P99 (ms) | 1.3189 | 1.2861 | -0.0328 (-2.48%) |
| Sequential read | 1 | 1 MiB | 8 | 2/2 | IOPS | 5715.1380 | 5715.9379 | +0.7999 (+0.01%) |
| Sequential read | 2 | 4 KiB | 8 | 2/2 | MiB/s | 383.5093 | 382.1464 | -1.3629 (-0.36%) |
| Sequential read | 2 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.2028 | 0.2028 | +0.0000 (+0.00%) |
| Sequential read | 2 | 4 KiB | 8 | 2/2 | IOPS | 98177.8430 | 97828.8114 | -349.0315 (-0.36%) |
| Sequential read | 2 | 16 KiB | 8 | 2/2 | MiB/s | 1525.4895 | 1512.0531 | -13.4365 (-0.88%) |
| Sequential read | 2 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.1935 | 0.1946 | +0.0010 (+0.53%) |
| Sequential read | 2 | 16 KiB | 8 | 2/2 | IOPS | 97630.6311 | 96770.7306 | -859.9006 (-0.88%) |
| Sequential read | 2 | 64 KiB | 8 | 2/2 | MiB/s | 5455.3717 | 5426.6945 | -28.6773 (-0.53%) |
| Sequential read | 2 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.2130 | 0.2130 | +0.0000 (+0.00%) |
| Sequential read | 2 | 64 KiB | 8 | 2/2 | IOPS | 87285.2810 | 86826.3782 | -458.9027 (-0.53%) |
| Sequential read | 2 | 256 KiB | 8 | 2/2 | MiB/s | 5718.2021 | 5717.4272 | -0.7749 (-0.01%) |
| Sequential read | 2 | 256 KiB | 8 | 2/2 | P99 (ms) | 0.7127 | 0.7086 | -0.0041 (-0.57%) |
| Sequential read | 2 | 256 KiB | 8 | 2/2 | IOPS | 22872.1419 | 22869.0754 | -3.0665 (-0.01%) |
| Sequential read | 2 | 1 MiB | 8 | 2/2 | MiB/s | 5714.2571 | 5714.8904 | +0.6332 (+0.01%) |
| Sequential read | 2 | 1 MiB | 8 | 2/2 | P99 (ms) | 2.7197 | 2.7034 | -0.0164 (-0.60%) |
| Sequential read | 2 | 1 MiB | 8 | 2/2 | IOPS | 5713.6906 | 5714.3238 | +0.6332 (+0.01%) |
| Sequential read | 4 | 4 KiB | 8 | 2/2 | MiB/s | 452.9569 | 451.5098 | -1.4471 (-0.32%) |
| Sequential read | 4 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.3420 | 0.3420 | +0.0000 (+0.00%) |
| Sequential read | 4 | 4 KiB | 8 | 2/2 | IOPS | 115955.2341 | 115584.6735 | -370.5606 (-0.32%) |
| Sequential read | 4 | 16 KiB | 8 | 2/2 | MiB/s | 1739.6932 | 1739.2236 | -0.4696 (-0.03%) |
| Sequential read | 4 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.3256 | 0.3256 | +0.0000 (+0.00%) |
| Sequential read | 4 | 16 KiB | 8 | 2/2 | IOPS | 111338.5318 | 111308.4461 | -30.0857 (-0.03%) |
| Sequential read | 4 | 64 KiB | 8 | 2/2 | MiB/s | 5691.2456 | 5690.8580 | -0.3876 (-0.01%) |
| Sequential read | 4 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.3994 | 0.4035 | +0.0041 (+1.03%) |
| Sequential read | 4 | 64 KiB | 8 | 2/2 | IOPS | 91058.0961 | 91051.8281 | -6.2680 (-0.01%) |
| Sequential read | 4 | 256 KiB | 8 | 2/2 | MiB/s | 5716.5878 | 5716.4045 | -0.1833 (-0.00%) |
| Sequential read | 4 | 256 KiB | 8 | 2/2 | P99 (ms) | 1.4172 | 1.4172 | +0.0000 (+0.00%) |
| Sequential read | 4 | 256 KiB | 8 | 2/2 | IOPS | 22864.7180 | 22863.9515 | -0.7666 (-0.00%) |
| Sequential read | 4 | 1 MiB | 8 | 2/2 | MiB/s | 5714.5475 | 5715.0806 | +0.5331 (+0.01%) |
| Sequential read | 4 | 1 MiB | 8 | 2/2 | P99 (ms) | 5.5378 | 5.5378 | +0.0000 (+0.00%) |
| Sequential read | 4 | 1 MiB | 8 | 2/2 | IOPS | 5712.8815 | 5713.4146 | +0.5331 (+0.01%) |
| Sequential read | 8 | 4 KiB | 8 | 2/2 | MiB/s | 472.2191 | 472.2022 | -0.0169 (-0.00%) |
| Sequential read | 8 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.5857 | 0.5939 | +0.0082 (+1.40%) |
| Sequential read | 8 | 4 KiB | 8 | 2/2 | IOPS | 120884.2581 | 120879.8747 | -4.3834 (-0.00%) |
| Sequential read | 8 | 16 KiB | 8 | 2/2 | MiB/s | 1808.8455 | 1808.4680 | -0.3776 (-0.02%) |
| Sequential read | 8 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.6717 | 0.6676 | -0.0041 (-0.61%) |
| Sequential read | 8 | 16 KiB | 8 | 2/2 | IOPS | 115762.1150 | 115738.1841 | -23.9309 (-0.02%) |
| Sequential read | 8 | 64 KiB | 8 | 2/2 | MiB/s | 5689.6873 | 5691.2538 | +1.5664 (+0.03%) |
| Sequential read | 8 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.7578 | 0.7578 | +0.0000 (+0.00%) |
| Sequential read | 8 | 64 KiB | 8 | 2/2 | IOPS | 91031.1313 | 91055.9941 | +24.8628 (+0.03%) |
| Sequential read | 8 | 256 KiB | 8 | 2/2 | MiB/s | 5715.3819 | 5710.4246 | -4.9573 (-0.09%) |
| Sequential read | 8 | 256 KiB | 8 | 2/2 | P99 (ms) | 2.8344 | 2.8344 | +0.0000 (+0.00%) |
| Sequential read | 8 | 256 KiB | 8 | 2/2 | IOPS | 22857.7618 | 22837.8324 | -19.9293 (-0.09%) |
| Sequential read | 8 | 1 MiB | 8 | 2/2 | MiB/s | 5715.8750 | 5715.1850 | -0.6900 (-0.01%) |
| Sequential read | 8 | 1 MiB | 8 | 2/2 | P99 (ms) | 11.0756 | 11.1411 | +0.0655 (+0.59%) |
| Sequential read | 8 | 1 MiB | 8 | 2/2 | IOPS | 5712.0778 | 5711.3879 | -0.6899 (-0.01%) |
| Sequential read | 16 | 4 KiB | 8 | 2/2 | MiB/s | 474.9850 | 474.9511 | -0.0339 (-0.01%) |
| Sequential read | 16 | 4 KiB | 8 | 2/2 | P99 (ms) | 1.1305 | 1.1387 | +0.0082 (+0.72%) |
| Sequential read | 16 | 4 KiB | 8 | 2/2 | IOPS | 121588.0216 | 121579.3555 | -8.6661 (-0.01%) |
| Sequential read | 16 | 16 KiB | 8 | 2/2 | MiB/s | 1823.2432 | 1823.0458 | -0.1974 (-0.01%) |
| Sequential read | 16 | 16 KiB | 8 | 2/2 | P99 (ms) | 1.2042 | 1.2042 | +0.0000 (+0.00%) |
| Sequential read | 16 | 16 KiB | 8 | 2/2 | IOPS | 116679.4311 | 116666.7989 | -12.6322 (-0.01%) |
| Sequential read | 16 | 64 KiB | 8 | 2/2 | MiB/s | 5689.2830 | 5689.5372 | +0.2542 (+0.00%) |
| Sequential read | 16 | 64 KiB | 8 | 2/2 | P99 (ms) | 1.4664 | 1.4664 | +0.0000 (+0.00%) |
| Sequential read | 16 | 64 KiB | 8 | 2/2 | IOPS | 91020.2965 | 91024.3634 | +4.0669 (+0.00%) |
| Sequential read | 16 | 256 KiB | 8 | 2/2 | MiB/s | 5715.6387 | 5715.8637 | +0.2249 (+0.00%) |
| Sequential read | 16 | 256 KiB | 8 | 2/2 | P99 (ms) | 5.6033 | 5.6033 | +0.0000 (+0.00%) |
| Sequential read | 16 | 256 KiB | 8 | 2/2 | IOPS | 22854.4915 | 22855.4245 | +0.9330 (+0.00%) |
| Sequential read | 16 | 1 MiB | 8 | 2/2 | MiB/s | 5607.6937 | 5612.0159 | +4.3222 (+0.08%) |
| Sequential read | 16 | 1 MiB | 8 | 2/2 | P99 (ms) | 27.6562 | 27.6562 | +0.0000 (+0.00%) |
| Sequential read | 16 | 1 MiB | 8 | 2/2 | IOPS | 5599.1675 | 5603.4902 | +4.3227 (+0.08%) |
| Sequential write | 1 | 4 KiB | 8 | 2/2 | MiB/s | 300.9953 | 291.8366 | -9.1587 (-3.04%) |
| Sequential write | 1 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.1106 | 0.1116 | +0.0010 (+0.93%) |
| Sequential write | 1 | 4 KiB | 8 | 2/2 | IOPS | 77054.6964 | 74710.1075 | -2344.5888 (-3.04%) |
| Sequential write | 1 | 16 KiB | 8 | 2/2 | MiB/s | 1142.8522 | 1118.5681 | -24.2840 (-2.12%) |
| Sequential write | 1 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.1172 | 0.1178 | +0.0005 (+0.44%) |
| Sequential write | 1 | 16 KiB | 8 | 2/2 | IOPS | 73142.3732 | 71588.3274 | -1554.0457 (-2.12%) |
| Sequential write | 1 | 64 KiB | 8 | 4/4 | MiB/s | 3291.7182 | 3237.0415 | -54.6767 (-1.66%) |
| Sequential write | 1 | 64 KiB | 8 | 4/4 | P99 (ms) | 0.1577 | 0.1577 | +0.0000 (+0.00%) |
| Sequential write | 1 | 64 KiB | 8 | 4/4 | IOPS | 52667.3572 | 51792.5638 | -874.7933 (-1.66%) |
| Sequential write | 1 | 256 KiB | 8 | 2/2 | MiB/s | 6462.7775 | 6461.4192 | -1.3582 (-0.02%) |
| Sequential write | 1 | 256 KiB | 8 | 2/2 | P99 (ms) | 0.3625 | 0.3604 | -0.0020 (-0.56%) |
| Sequential write | 1 | 256 KiB | 8 | 2/2 | IOPS | 25851.0766 | 25845.5770 | -5.4996 (-0.02%) |
| Sequential write | 1 | 1 MiB | 8 | 2/2 | MiB/s | 6436.0709 | 6436.6085 | +0.5375 (+0.01%) |
| Sequential write | 1 | 1 MiB | 8 | 2/2 | P99 (ms) | 1.3025 | 1.2780 | -0.0246 (-1.89%) |
| Sequential write | 1 | 1 MiB | 8 | 2/2 | IOPS | 6436.0709 | 6436.5751 | +0.5042 (+0.01%) |
| Sequential write | 2 | 4 KiB | 8 | 2/2 | MiB/s | 381.2235 | 378.6861 | -2.5374 (-0.67%) |
| Sequential write | 2 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.1874 | 0.1894 | +0.0020 (+1.09%) |
| Sequential write | 2 | 4 KiB | 8 | 2/2 | IOPS | 97592.5272 | 96942.9120 | -649.6151 (-0.67%) |
| Sequential write | 2 | 16 KiB | 8 | 2/2 | MiB/s | 1468.0178 | 1462.5848 | -5.4331 (-0.37%) |
| Sequential write | 2 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.1987 | 0.1976 | -0.0010 (-0.52%) |
| Sequential write | 2 | 16 KiB | 8 | 2/2 | IOPS | 93952.5089 | 93604.7597 | -347.7492 (-0.37%) |
| Sequential write | 2 | 64 KiB | 8 | 2/2 | MiB/s | 4191.2894 | 4162.2079 | -29.0814 (-0.69%) |
| Sequential write | 2 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.2765 | 0.2785 | +0.0020 (+0.74%) |
| Sequential write | 2 | 64 KiB | 8 | 2/2 | IOPS | 67059.9965 | 66594.6270 | -465.3695 (-0.69%) |
| Sequential write | 2 | 256 KiB | 8 | 2/2 | MiB/s | 6475.4525 | 6476.1349 | +0.6824 (+0.01%) |
| Sequential write | 2 | 256 KiB | 8 | 2/2 | P99 (ms) | 0.7741 | 0.7700 | -0.0041 (-0.53%) |
| Sequential write | 2 | 256 KiB | 8 | 2/2 | IOPS | 25901.2767 | 25903.8731 | +2.5964 (+0.01%) |
| Sequential write | 2 | 1 MiB | 8 | 2/2 | MiB/s | 6446.5774 | 6445.0925 | -1.4848 (-0.02%) |
| Sequential write | 2 | 1 MiB | 8 | 2/2 | P99 (ms) | 2.5723 | 2.5723 | -0.0000 (-0.00%) |
| Sequential write | 2 | 1 MiB | 8 | 2/2 | IOPS | 6445.9441 | 6444.4926 | -1.4515 (-0.02%) |
| Sequential write | 4 | 4 KiB | 8 | 2/2 | MiB/s | 413.3274 | 413.8188 | +0.4914 (+0.12%) |
| Sequential write | 4 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.3154 | 0.3133 | -0.0020 (-0.65%) |
| Sequential write | 4 | 4 KiB | 8 | 2/2 | IOPS | 105810.1192 | 105935.7752 | +125.6560 (+0.12%) |
| Sequential write | 4 | 16 KiB | 8 | 2/2 | MiB/s | 1601.7538 | 1601.3565 | -0.3973 (-0.02%) |
| Sequential write | 4 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.3256 | 0.3277 | +0.0020 (+0.63%) |
| Sequential write | 4 | 16 KiB | 8 | 2/2 | IOPS | 102510.4124 | 102484.9517 | -25.4607 (-0.02%) |
| Sequential write | 4 | 64 KiB | 8 | 2/2 | MiB/s | 4464.9315 | 4465.2405 | +0.3090 (+0.01%) |
| Sequential write | 4 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.4854 | 0.4813 | -0.0041 (-0.84%) |
| Sequential write | 4 | 64 KiB | 8 | 2/2 | IOPS | 71437.1042 | 71442.1816 | +5.0774 (+0.01%) |
| Sequential write | 4 | 256 KiB | 8 | 2/2 | MiB/s | 6477.7113 | 6478.0196 | +0.3083 (+0.00%) |
| Sequential write | 4 | 256 KiB | 8 | 2/2 | P99 (ms) | 1.4090 | 1.4172 | +0.0082 (+0.58%) |
| Sequential write | 4 | 256 KiB | 8 | 2/2 | IOPS | 25909.1788 | 25910.3786 | +1.1998 (+0.00%) |
| Sequential write | 4 | 1 MiB | 8 | 2/2 | MiB/s | 6393.8354 | 6396.3012 | +2.4658 (+0.04%) |
| Sequential write | 4 | 1 MiB | 8 | 2/2 | P99 (ms) | 5.2101 | 5.2429 | +0.0328 (+0.63%) |
| Sequential write | 4 | 1 MiB | 8 | 2/2 | IOPS | 6392.1360 | 6394.6684 | +2.5325 (+0.04%) |
| Sequential write | 8 | 4 KiB | 8 | 2/2 | MiB/s | 422.5068 | 422.3278 | -0.1790 (-0.04%) |
| Sequential write | 8 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.6103 | 0.6103 | +0.0000 (+0.00%) |
| Sequential write | 8 | 4 KiB | 8 | 2/2 | IOPS | 108157.9187 | 108112.0592 | -45.8595 (-0.04%) |
| Sequential write | 8 | 16 KiB | 8 | 2/2 | MiB/s | 1634.5014 | 1635.6698 | +1.1683 (+0.07%) |
| Sequential write | 8 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.6349 | 0.6349 | +0.0000 (+0.00%) |
| Sequential write | 8 | 16 KiB | 8 | 2/2 | IOPS | 104604.2597 | 104679.0335 | +74.7738 (+0.07%) |
| Sequential write | 8 | 64 KiB | 8 | 2/2 | MiB/s | 4515.9833 | 4521.0083 | +5.0250 (+0.11%) |
| Sequential write | 8 | 64 KiB | 8 | 2/2 | P99 (ms) | 1.0199 | 1.0199 | +0.0000 (+0.00%) |
| Sequential write | 8 | 64 KiB | 8 | 2/2 | IOPS | 72251.9664 | 72332.2662 | +80.2998 (+0.11%) |
| Sequential write | 8 | 256 KiB | 8 | 2/2 | MiB/s | 6472.3389 | 6473.5220 | +1.1831 (+0.02%) |
| Sequential write | 8 | 256 KiB | 8 | 2/2 | P99 (ms) | 2.5395 | 2.5395 | +0.0000 (+0.00%) |
| Sequential write | 8 | 256 KiB | 8 | 2/2 | IOPS | 25885.4896 | 25890.1220 | +4.6324 (+0.02%) |
| Sequential write | 8 | 1 MiB | 8 | 2/2 | MiB/s | 6223.0180 | 6225.3238 | +2.3058 (+0.04%) |
| Sequential write | 8 | 1 MiB | 8 | 2/2 | P99 (ms) | 10.8790 | 10.8134 | -0.0655 (-0.60%) |
| Sequential write | 8 | 1 MiB | 8 | 2/2 | IOPS | 6219.1872 | 6221.3596 | +2.1724 (+0.03%) |
| Sequential write | 16 | 4 KiB | 8 | 2/2 | MiB/s | 422.5387 | 422.5256 | -0.0131 (-0.00%) |
| Sequential write | 16 | 4 KiB | 8 | 2/2 | P99 (ms) | 1.2206 | 1.2124 | -0.0082 (-0.67%) |
| Sequential write | 16 | 4 KiB | 8 | 2/2 | IOPS | 108161.8451 | 108158.4122 | -3.4329 (-0.00%) |
| Sequential write | 16 | 16 KiB | 8 | 2/2 | MiB/s | 1635.6928 | 1635.8649 | +0.1720 (+0.01%) |
| Sequential write | 16 | 16 KiB | 8 | 2/2 | P99 (ms) | 1.2534 | 1.2534 | +0.0000 (+0.00%) |
| Sequential write | 16 | 16 KiB | 8 | 2/2 | IOPS | 104676.2098 | 104687.2860 | +11.0762 (+0.01%) |
| Sequential write | 16 | 64 KiB | 8 | 2/2 | MiB/s | 4525.6330 | 4525.0791 | -0.5539 (-0.01%) |
| Sequential write | 16 | 64 KiB | 8 | 2/2 | P99 (ms) | 1.9743 | 1.9743 | +0.0000 (+0.00%) |
| Sequential write | 16 | 64 KiB | 8 | 2/2 | IOPS | 72401.9635 | 72393.1673 | -8.7961 (-0.01%) |
| Sequential write | 16 | 256 KiB | 8 | 2/2 | MiB/s | 6434.8384 | 6432.5891 | -2.2493 (-0.03%) |
| Sequential write | 16 | 256 KiB | 8 | 2/2 | P99 (ms) | 5.0790 | 5.0790 | +0.0000 (+0.00%) |
| Sequential write | 16 | 256 KiB | 8 | 2/2 | IOPS | 25731.2896 | 25722.2592 | -9.0303 (-0.04%) |
| Sequential write | 16 | 1 MiB | 8 | 2/2 | MiB/s | 6155.7806 | 6148.4578 | -7.3228 (-0.12%) |
| Sequential write | 16 | 1 MiB | 8 | 2/2 | P99 (ms) | 24.5105 | 24.9037 | +0.3932 (+1.60%) |
| Sequential write | 16 | 1 MiB | 8 | 2/2 | IOPS | 6147.2539 | 6139.9307 | -7.3231 (-0.12%) |
| Random read | 1 | 4 KiB | 8 | 2/2 | MiB/s | 309.0207 | 302.2950 | -6.7257 (-2.18%) |
| Random read | 1 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.1198 | 0.1203 | +0.0005 (+0.43%) |
| Random read | 1 | 4 KiB | 8 | 2/2 | IOPS | 79109.1927 | 77387.4483 | -1721.7444 (-2.18%) |
| Random read | 1 | 16 KiB | 8 | 2/2 | MiB/s | 1152.8044 | 1124.5193 | -28.2851 (-2.45%) |
| Random read | 1 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.1244 | 0.1249 | +0.0005 (+0.41%) |
| Random read | 1 | 16 KiB | 8 | 2/2 | IOPS | 73779.3499 | 71969.1021 | -1810.2479 (-2.45%) |
| Random read | 1 | 64 KiB | 8 | 2/2 | MiB/s | 4316.5013 | 4222.8935 | -93.6079 (-2.17%) |
| Random read | 1 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.1306 | 0.1306 | +0.0000 (+0.00%) |
| Random read | 1 | 64 KiB | 8 | 2/2 | IOPS | 69063.8212 | 67566.0956 | -1497.7256 (-2.17%) |
| Random read | 1 | 256 KiB | 8 | 2/2 | MiB/s | 5715.8189 | 5716.2106 | +0.3916 (+0.01%) |
| Random read | 1 | 256 KiB | 8 | 2/2 | P99 (ms) | 0.3564 | 0.3543 | -0.0020 (-0.57%) |
| Random read | 1 | 256 KiB | 8 | 2/2 | IOPS | 22863.2091 | 22864.7090 | +1.4999 (+0.01%) |
| Random read | 1 | 1 MiB | 8 | 2/2 | MiB/s | 5715.3380 | 5715.5046 | +0.1666 (+0.00%) |
| Random read | 1 | 1 MiB | 8 | 2/2 | P99 (ms) | 1.3189 | 1.2861 | -0.0328 (-2.48%) |
| Random read | 1 | 1 MiB | 8 | 2/2 | IOPS | 5715.2713 | 5715.4379 | +0.1666 (+0.00%) |
| Random read | 2 | 4 KiB | 8 | 2/2 | MiB/s | 387.1479 | 383.5111 | -3.6368 (-0.94%) |
| Random read | 2 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.1997 | 0.2028 | +0.0031 (+1.54%) |
| Random read | 2 | 4 KiB | 8 | 2/2 | IOPS | 99109.1247 | 98178.1096 | -931.0151 (-0.94%) |
| Random read | 2 | 16 KiB | 8 | 2/2 | MiB/s | 1469.8014 | 1454.6463 | -15.1552 (-1.03%) |
| Random read | 2 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.2109 | 0.2120 | +0.0010 (+0.49%) |
| Random read | 2 | 16 KiB | 8 | 2/2 | IOPS | 94066.6261 | 93096.7269 | -969.8993 (-1.03%) |
| Random read | 2 | 64 KiB | 8 | 2/2 | MiB/s | 5509.0365 | 5486.8509 | -22.1857 (-0.40%) |
| Random read | 2 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.2161 | 0.2140 | -0.0020 (-0.95%) |
| Random read | 2 | 64 KiB | 8 | 2/2 | IOPS | 88143.9182 | 87788.8807 | -355.0374 (-0.40%) |
| Random read | 2 | 256 KiB | 8 | 2/2 | MiB/s | 5603.6681 | 5593.1771 | -10.4910 (-0.19%) |
| Random read | 2 | 256 KiB | 8 | 2/2 | P99 (ms) | 1.3763 | 1.3926 | +0.0164 (+1.19%) |
| Random read | 2 | 256 KiB | 8 | 2/2 | IOPS | 22414.0724 | 22372.0419 | -42.0305 (-0.19%) |
| Random read | 2 | 1 MiB | 8 | 2/2 | MiB/s | 5714.7570 | 5714.5238 | -0.2333 (-0.00%) |
| Random read | 2 | 1 MiB | 8 | 2/2 | P99 (ms) | 3.0966 | 3.1785 | +0.0819 (+2.65%) |
| Random read | 2 | 1 MiB | 8 | 2/2 | IOPS | 5714.1572 | 5713.9239 | -0.2333 (-0.00%) |
| Random read | 4 | 4 KiB | 8 | 2/2 | MiB/s | 423.4023 | 424.6176 | +1.2152 (+0.29%) |
| Random read | 4 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.3686 | 0.3645 | -0.0041 (-1.11%) |
| Random read | 4 | 4 KiB | 8 | 2/2 | IOPS | 108389.2665 | 108700.2992 | +311.0326 (+0.29%) |
| Random read | 4 | 16 KiB | 8 | 2/2 | MiB/s | 1657.3733 | 1665.6206 | +8.2473 (+0.50%) |
| Random read | 4 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.3543 | 0.3523 | -0.0020 (-0.58%) |
| Random read | 4 | 16 KiB | 8 | 2/2 | IOPS | 106070.0907 | 106598.0203 | +527.9296 (+0.50%) |
| Random read | 4 | 64 KiB | 8 | 2/2 | MiB/s | 5691.1873 | 5691.0226 | -0.1647 (-0.00%) |
| Random read | 4 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.4035 | 0.4035 | +0.0000 (+0.00%) |
| Random read | 4 | 64 KiB | 8 | 2/2 | IOPS | 91057.1962 | 91054.5947 | -2.6015 (-0.00%) |
| Random read | 4 | 256 KiB | 8 | 2/2 | MiB/s | 5716.8378 | 5715.9629 | -0.8749 (-0.02%) |
| Random read | 4 | 256 KiB | 8 | 2/2 | P99 (ms) | 1.7613 | 1.7531 | -0.0082 (-0.47%) |
| Random read | 4 | 256 KiB | 8 | 2/2 | IOPS | 22865.7179 | 22862.1850 | -3.5329 (-0.02%) |
| Random read | 4 | 1 MiB | 8 | 2/2 | MiB/s | 5715.4805 | 5716.2468 | +0.7664 (+0.01%) |
| Random read | 4 | 1 MiB | 8 | 2/2 | P99 (ms) | 5.6689 | 5.7016 | +0.0328 (+0.58%) |
| Random read | 4 | 1 MiB | 8 | 2/2 | IOPS | 5713.8478 | 5714.5475 | +0.6997 (+0.01%) |
| Random read | 8 | 4 KiB | 8 | 2/2 | MiB/s | 432.9256 | 432.6783 | -0.2472 (-0.06%) |
| Random read | 8 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.6840 | 0.6840 | +0.0000 (+0.00%) |
| Random read | 8 | 4 KiB | 8 | 2/2 | IOPS | 110825.1117 | 110761.8159 | -63.2958 (-0.06%) |
| Random read | 8 | 16 KiB | 8 | 2/2 | MiB/s | 1720.3559 | 1724.1407 | +3.7848 (+0.22%) |
| Random read | 8 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.7373 | 0.7332 | -0.0041 (-0.56%) |
| Random read | 8 | 16 KiB | 8 | 2/2 | IOPS | 110098.7779 | 110341.0709 | +242.2930 (+0.22%) |
| Random read | 8 | 64 KiB | 8 | 2/2 | MiB/s | 5691.9851 | 5691.7664 | -0.2187 (-0.00%) |
| Random read | 8 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.7578 | 0.7578 | +0.0000 (+0.00%) |
| Random read | 8 | 64 KiB | 8 | 2/2 | IOPS | 91067.7288 | 91064.2624 | -3.4664 (-0.00%) |
| Random read | 8 | 256 KiB | 8 | 2/2 | MiB/s | 5715.7985 | 5716.0151 | +0.2166 (+0.00%) |
| Random read | 8 | 256 KiB | 8 | 2/2 | P99 (ms) | 2.8836 | 2.9000 | +0.0164 (+0.57%) |
| Random read | 8 | 256 KiB | 8 | 2/2 | IOPS | 22859.3615 | 22860.2280 | +0.8665 (+0.00%) |
| Random read | 8 | 1 MiB | 8 | 2/2 | MiB/s | 5716.0843 | 5716.5173 | +0.4330 (+0.01%) |
| Random read | 8 | 1 MiB | 8 | 2/2 | P99 (ms) | 11.2067 | 11.2067 | +0.0000 (+0.00%) |
| Random read | 8 | 1 MiB | 8 | 2/2 | IOPS | 5712.2872 | 5712.7203 | +0.4330 (+0.01%) |
| Random read | 16 | 4 KiB | 8 | 2/2 | MiB/s | 434.8853 | 435.1430 | +0.2577 (+0.06%) |
| Random read | 16 | 4 KiB | 8 | 2/2 | P99 (ms) | 1.2616 | 1.2698 | +0.0082 (+0.65%) |
| Random read | 16 | 4 KiB | 8 | 2/2 | IOPS | 111322.5093 | 111388.4149 | +65.9056 (+0.06%) |
| Random read | 16 | 16 KiB | 8 | 2/2 | MiB/s | 1724.4565 | 1721.8928 | -2.5637 (-0.15%) |
| Random read | 16 | 16 KiB | 8 | 2/2 | P99 (ms) | 1.3189 | 1.3189 | +0.0000 (+0.00%) |
| Random read | 16 | 16 KiB | 8 | 2/2 | IOPS | 110356.8857 | 110192.9409 | -163.9448 (-0.15%) |
| Random read | 16 | 64 KiB | 8 | 2/2 | MiB/s | 5689.4976 | 5689.6622 | +0.1646 (+0.00%) |
| Random read | 16 | 64 KiB | 8 | 2/2 | P99 (ms) | 1.4664 | 1.4664 | +0.0000 (+0.00%) |
| Random read | 16 | 64 KiB | 8 | 2/2 | IOPS | 91023.7968 | 91026.3632 | +2.5663 (+0.00%) |
| Random read | 16 | 256 KiB | 8 | 2/2 | MiB/s | 5716.4884 | 5716.5717 | +0.0833 (+0.00%) |
| Random read | 16 | 256 KiB | 8 | 2/2 | P99 (ms) | 5.6033 | 5.6361 | +0.0328 (+0.58%) |
| Random read | 16 | 256 KiB | 8 | 2/2 | IOPS | 22857.9235 | 22858.2234 | +0.2999 (+0.00%) |
| Random read | 16 | 1 MiB | 8 | 2/2 | MiB/s | 5609.0721 | 5610.8040 | +1.7318 (+0.03%) |
| Random read | 16 | 1 MiB | 8 | 2/2 | P99 (ms) | 27.7873 | 27.6562 | -0.1311 (-0.47%) |
| Random read | 16 | 1 MiB | 8 | 2/2 | IOPS | 5600.5462 | 5602.2780 | +1.7318 (+0.03%) |
| Random write | 1 | 4 KiB | 8 | 2/2 | MiB/s | 276.4112 | 270.4685 | -5.9426 (-2.15%) |
| Random write | 1 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.1249 | 0.1254 | +0.0005 (+0.41%) |
| Random write | 1 | 4 KiB | 8 | 2/2 | IOPS | 70761.2628 | 69239.7469 | -1521.5159 (-2.15%) |
| Random write | 1 | 16 KiB | 8 | 2/2 | MiB/s | 1080.1212 | 1057.2864 | -22.8347 (-2.11%) |
| Random write | 1 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.1254 | 0.1265 | +0.0010 (+0.82%) |
| Random write | 1 | 16 KiB | 8 | 2/2 | IOPS | 69127.5545 | 67666.2317 | -1461.3228 (-2.11%) |
| Random write | 1 | 64 KiB | 8 | 2/2 | MiB/s | 3863.0787 | 3790.6890 | -72.3897 (-1.87%) |
| Random write | 1 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.1331 | 0.1341 | +0.0010 (+0.77%) |
| Random write | 1 | 64 KiB | 8 | 2/2 | IOPS | 61808.9588 | 60650.9233 | -1158.0355 (-1.87%) |
| Random write | 1 | 256 KiB | 8 | 2/2 | MiB/s | 5943.8621 | 5936.7709 | -7.0912 (-0.12%) |
| Random write | 1 | 256 KiB | 8 | 2/2 | P99 (ms) | 0.8356 | 0.8479 | +0.0123 (+1.47%) |
| Random write | 1 | 256 KiB | 8 | 2/2 | IOPS | 23775.3483 | 23746.9169 | -28.4314 (-0.12%) |
| Random write | 1 | 1 MiB | 8 | 2/2 | MiB/s | 6356.1312 | 6362.6636 | +6.5324 (+0.10%) |
| Random write | 1 | 1 MiB | 8 | 2/2 | P99 (ms) | 2.0767 | 2.0398 | -0.0369 (-1.78%) |
| Random write | 1 | 1 MiB | 8 | 2/2 | IOPS | 6356.0312 | 6362.4636 | +6.4324 (+0.10%) |
| Random write | 2 | 4 KiB | 8 | 2/2 | MiB/s | 353.7645 | 348.2326 | -5.5319 (-1.56%) |
| Random write | 2 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.2068 | 0.2109 | +0.0041 (+1.98%) |
| Random write | 2 | 4 KiB | 8 | 2/2 | IOPS | 90562.8750 | 89146.7706 | -1416.1043 (-1.56%) |
| Random write | 2 | 16 KiB | 8 | 2/2 | MiB/s | 1385.0594 | 1378.9362 | -6.1232 (-0.44%) |
| Random write | 2 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.2140 | 0.2150 | +0.0010 (+0.48%) |
| Random write | 2 | 16 KiB | 8 | 2/2 | IOPS | 88643.2022 | 88251.2499 | -391.9522 (-0.44%) |
| Random write | 2 | 64 KiB | 8 | 2/2 | MiB/s | 5104.8133 | 5100.5512 | -4.2621 (-0.08%) |
| Random write | 2 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.2335 | 0.2314 | -0.0020 (-0.88%) |
| Random write | 2 | 64 KiB | 8 | 2/2 | IOPS | 81676.2460 | 81608.1856 | -68.0604 (-0.08%) |
| Random write | 2 | 256 KiB | 8 | 2/2 | MiB/s | 6142.6238 | 6147.9103 | +5.2865 (+0.09%) |
| Random write | 2 | 256 KiB | 8 | 2/2 | P99 (ms) | 1.5401 | 1.5237 | -0.0164 (-1.06%) |
| Random write | 2 | 256 KiB | 8 | 2/2 | IOPS | 24569.7953 | 24591.0081 | +21.2127 (+0.09%) |
| Random write | 2 | 1 MiB | 8 | 2/2 | MiB/s | 6479.0202 | 6479.4041 | +0.3839 (+0.01%) |
| Random write | 2 | 1 MiB | 8 | 2/2 | P99 (ms) | 3.3751 | 3.3260 | -0.0492 (-1.46%) |
| Random write | 2 | 1 MiB | 8 | 2/2 | IOPS | 6478.4203 | 6478.7709 | +0.3506 (+0.01%) |
| Random write | 4 | 4 KiB | 8 | 2/2 | MiB/s | 379.6817 | 379.6567 | -0.0250 (-0.01%) |
| Random write | 4 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.3502 | 0.3482 | -0.0020 (-0.58%) |
| Random write | 4 | 4 KiB | 8 | 2/2 | IOPS | 97196.7404 | 97190.2413 | -6.4991 (-0.01%) |
| Random write | 4 | 16 KiB | 8 | 2/2 | MiB/s | 1499.0876 | 1501.0019 | +1.9143 (+0.13%) |
| Random write | 4 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.3543 | 0.3523 | -0.0020 (-0.58%) |
| Random write | 4 | 16 KiB | 8 | 2/2 | IOPS | 95939.9079 | 96062.2917 | +122.3838 (+0.13%) |
| Random write | 4 | 64 KiB | 8 | 2/2 | MiB/s | 5742.7426 | 5743.3629 | +0.6203 (+0.01%) |
| Random write | 4 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.4035 | 0.4035 | +0.0000 (+0.00%) |
| Random write | 4 | 64 KiB | 8 | 2/2 | IOPS | 91882.0824 | 91891.8739 | +9.7915 (+0.01%) |
| Random write | 4 | 256 KiB | 8 | 2/2 | MiB/s | 6481.5601 | 6481.4691 | -0.0910 (-0.00%) |
| Random write | 4 | 256 KiB | 8 | 2/2 | P99 (ms) | 1.9087 | 1.9087 | +0.0000 (+0.00%) |
| Random write | 4 | 256 KiB | 8 | 2/2 | IOPS | 25924.5074 | 25924.2101 | -0.2973 (-0.00%) |
| Random write | 4 | 1 MiB | 8 | 2/2 | MiB/s | 6442.3192 | 6442.2045 | -0.1147 (-0.00%) |
| Random write | 4 | 1 MiB | 8 | 2/2 | P99 (ms) | 5.4067 | 5.4067 | +0.0000 (+0.00%) |
| Random write | 4 | 1 MiB | 8 | 2/2 | IOPS | 6440.5531 | 6440.5385 | -0.0147 (-0.00%) |
| Random write | 8 | 4 KiB | 8 | 2/2 | MiB/s | 384.9587 | 385.0680 | +0.1093 (+0.03%) |
| Random write | 8 | 4 KiB | 8 | 2/2 | P99 (ms) | 0.6840 | 0.6840 | +0.0000 (+0.00%) |
| Random write | 8 | 4 KiB | 8 | 2/2 | IOPS | 98545.6303 | 98573.5102 | +27.8799 (+0.03%) |
| Random write | 8 | 16 KiB | 8 | 2/2 | MiB/s | 1523.2154 | 1523.8495 | +0.6341 (+0.04%) |
| Random write | 8 | 16 KiB | 8 | 2/2 | P99 (ms) | 0.6922 | 0.6881 | -0.0041 (-0.59%) |
| Random write | 8 | 16 KiB | 8 | 2/2 | IOPS | 97481.9859 | 97522.4985 | +40.5126 (+0.04%) |
| Random write | 8 | 64 KiB | 8 | 2/2 | MiB/s | 5844.8541 | 5842.2679 | -2.5862 (-0.04%) |
| Random write | 8 | 64 KiB | 8 | 2/2 | P99 (ms) | 0.7250 | 0.7250 | +0.0000 (+0.00%) |
| Random write | 8 | 64 KiB | 8 | 2/2 | IOPS | 93513.8324 | 93472.3865 | -41.4459 (-0.04%) |
| Random write | 8 | 256 KiB | 8 | 2/2 | MiB/s | 6478.7376 | 6480.7872 | +2.0496 (+0.03%) |
| Random write | 8 | 256 KiB | 8 | 2/2 | P99 (ms) | 2.7197 | 2.7034 | -0.0164 (-0.60%) |
| Random write | 8 | 256 KiB | 8 | 2/2 | IOPS | 25911.1844 | 25919.3161 | +8.1317 (+0.03%) |
| Random write | 8 | 1 MiB | 8 | 2/2 | MiB/s | 6343.0380 | 6341.6389 | -1.3991 (-0.02%) |
| Random write | 8 | 1 MiB | 8 | 2/2 | P99 (ms) | 10.2892 | 10.2892 | +0.0000 (+0.00%) |
| Random write | 8 | 1 MiB | 8 | 2/2 | IOPS | 6339.2738 | 6337.9081 | -1.3658 (-0.02%) |
| Random write | 16 | 4 KiB | 8 | 2/2 | MiB/s | 385.4297 | 385.4800 | +0.0503 (+0.01%) |
| Random write | 16 | 4 KiB | 8 | 2/2 | P99 (ms) | 1.3517 | 1.3517 | +0.0000 (+0.00%) |
| Random write | 16 | 4 KiB | 8 | 2/2 | IOPS | 98661.8784 | 98674.6836 | +12.8052 (+0.01%) |
| Random write | 16 | 16 KiB | 8 | 2/2 | MiB/s | 1526.5497 | 1528.6175 | +2.0678 (+0.14%) |
| Random write | 16 | 16 KiB | 8 | 2/2 | P99 (ms) | 1.3763 | 1.3517 | -0.0246 (-1.79%) |
| Random write | 16 | 16 KiB | 8 | 2/2 | IOPS | 97690.9849 | 97823.4235 | +132.4387 (+0.14%) |
| Random write | 16 | 64 KiB | 8 | 2/2 | MiB/s | 5860.6165 | 5860.6477 | +0.0312 (+0.00%) |
| Random write | 16 | 64 KiB | 8 | 2/2 | P99 (ms) | 1.4172 | 1.4172 | +0.0000 (+0.00%) |
| Random write | 16 | 64 KiB | 8 | 2/2 | IOPS | 93761.6984 | 93762.1984 | +0.4999 (+0.00%) |
| Random write | 16 | 256 KiB | 8 | 2/2 | MiB/s | 6443.7104 | 6443.3855 | -0.3249 (-0.01%) |
| Random write | 16 | 256 KiB | 8 | 2/2 | P99 (ms) | 5.0790 | 5.0463 | -0.0328 (-0.65%) |
| Random write | 16 | 256 KiB | 8 | 2/2 | IOPS | 25766.7777 | 25765.4449 | -1.3329 (-0.01%) |
| Random write | 16 | 1 MiB | 8 | 2/2 | MiB/s | 6189.0884 | 6193.5516 | +4.4632 (+0.07%) |
| Random write | 16 | 1 MiB | 8 | 2/2 | P99 (ms) | 24.2483 | 24.3794 | +0.1311 (+0.54%) |
| Random write | 16 | 1 MiB | 8 | 2/2 | IOPS | 6180.5616 | 6185.0248 | +4.4632 (+0.07%) |
| Sequential read | 1 | 4 KiB | 16 | 2/2 | MiB/s | 405.0966 | 390.6908 | -14.4057 (-3.56%) |
| Sequential read | 1 | 4 KiB | 16 | 2/2 | P99 (ms) | 0.1884 | 0.1874 | -0.0010 (-0.54%) |
| Sequential read | 1 | 4 KiB | 16 | 2/2 | IOPS | 103704.6530 | 100016.7190 | -3687.9341 (-3.56%) |
| Sequential read | 1 | 16 KiB | 16 | 2/2 | MiB/s | 1514.9673 | 1499.2960 | -15.6714 (-1.03%) |
| Sequential read | 1 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.1905 | 0.1935 | +0.0031 (+1.61%) |
| Sequential read | 1 | 16 KiB | 16 | 2/2 | IOPS | 96957.7425 | 95954.7417 | -1003.0008 (-1.03%) |
| Sequential read | 1 | 64 KiB | 16 | 2/2 | MiB/s | 5402.0389 | 5378.9953 | -23.0436 (-0.43%) |
| Sequential read | 1 | 64 KiB | 16 | 2/2 | P99 (ms) | 0.2222 | 0.2191 | -0.0031 (-1.38%) |
| Sequential read | 1 | 64 KiB | 16 | 2/2 | IOPS | 86432.3562 | 86063.6915 | -368.6647 (-0.43%) |
| Sequential read | 1 | 256 KiB | 16 | 2/2 | MiB/s | 5686.1043 | 5703.2864 | +17.1822 (+0.30%) |
| Sequential read | 1 | 256 KiB | 16 | 2/2 | P99 (ms) | 0.9544 | 0.9626 | +0.0082 (+0.86%) |
| Sequential read | 1 | 256 KiB | 16 | 2/2 | IOPS | 22744.3504 | 22813.1458 | +68.7954 (+0.30%) |
| Sequential read | 1 | 1 MiB | 16 | 2/2 | MiB/s | 5712.8908 | 5712.3242 | -0.5666 (-0.01%) |
| Sequential read | 1 | 1 MiB | 16 | 2/2 | P99 (ms) | 2.7853 | 2.7689 | -0.0164 (-0.59%) |
| Sequential read | 1 | 1 MiB | 16 | 2/2 | IOPS | 5712.8241 | 5712.2909 | -0.5332 (-0.01%) |
| Sequential read | 2 | 4 KiB | 16 | 2/2 | MiB/s | 451.4903 | 450.6867 | -0.8036 (-0.18%) |
| Sequential read | 2 | 4 KiB | 16 | 2/2 | P99 (ms) | 0.3441 | 0.3441 | +0.0000 (+0.00%) |
| Sequential read | 2 | 4 KiB | 16 | 2/2 | IOPS | 115580.3157 | 115374.4834 | -205.8323 (-0.18%) |
| Sequential read | 2 | 16 KiB | 16 | 2/2 | MiB/s | 1733.1225 | 1734.3417 | +1.2192 (+0.07%) |
| Sequential read | 2 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.3297 | 0.3256 | -0.0041 (-1.24%) |
| Sequential read | 2 | 16 KiB | 16 | 2/2 | IOPS | 110918.5060 | 110996.6669 | +78.1609 (+0.07%) |
| Sequential read | 2 | 64 KiB | 16 | 2/2 | MiB/s | 5686.1918 | 5687.6604 | +1.4686 (+0.03%) |
| Sequential read | 2 | 64 KiB | 16 | 2/2 | P99 (ms) | 0.4035 | 0.4035 | +0.0000 (+0.00%) |
| Sequential read | 2 | 64 KiB | 16 | 2/2 | IOPS | 90977.7030 | 91001.3669 | +23.6639 (+0.03%) |
| Sequential read | 2 | 256 KiB | 16 | 2/2 | MiB/s | 5714.5797 | 5711.5218 | -3.0579 (-0.05%) |
| Sequential read | 2 | 256 KiB | 16 | 2/2 | P99 (ms) | 1.6794 | 1.7449 | +0.0655 (+3.90%) |
| Sequential read | 2 | 256 KiB | 16 | 2/2 | IOPS | 22857.1857 | 22844.8873 | -12.2984 (-0.05%) |
| Sequential read | 2 | 1 MiB | 16 | 2/2 | MiB/s | 5713.9716 | 5714.3143 | +0.3427 (+0.01%) |
| Sequential read | 2 | 1 MiB | 16 | 2/2 | P99 (ms) | 5.6033 | 5.6033 | +0.0000 (+0.00%) |
| Sequential read | 2 | 1 MiB | 16 | 2/2 | IOPS | 5712.8387 | 5713.1481 | +0.3094 (+0.01%) |
| Sequential read | 4 | 4 KiB | 16 | 2/2 | MiB/s | 467.3781 | 467.6462 | +0.2681 (+0.06%) |
| Sequential read | 4 | 4 KiB | 16 | 2/2 | P99 (ms) | 0.5816 | 0.5734 | -0.0082 (-1.41%) |
| Sequential read | 4 | 4 KiB | 16 | 2/2 | IOPS | 119645.3570 | 119713.9979 | +68.6410 (+0.06%) |
| Sequential read | 4 | 16 KiB | 16 | 2/2 | MiB/s | 1802.5933 | 1804.5948 | +2.0015 (+0.11%) |
| Sequential read | 4 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.6676 | 0.6717 | +0.0041 (+0.61%) |
| Sequential read | 4 | 16 KiB | 16 | 2/2 | IOPS | 115362.4706 | 115490.7679 | +128.2973 (+0.11%) |
| Sequential read | 4 | 64 KiB | 16 | 2/2 | MiB/s | 5690.2581 | 5690.8810 | +0.6230 (+0.01%) |
| Sequential read | 4 | 64 KiB | 16 | 2/2 | P99 (ms) | 0.7578 | 0.7578 | +0.0000 (+0.00%) |
| Sequential read | 4 | 64 KiB | 16 | 2/2 | IOPS | 91040.7959 | 91050.6633 | +9.8673 (+0.01%) |
| Sequential read | 4 | 256 KiB | 16 | 2/2 | MiB/s | 5714.6904 | 5715.0820 | +0.3916 (+0.01%) |
| Sequential read | 4 | 256 KiB | 16 | 2/2 | P99 (ms) | 3.1130 | 3.1293 | +0.0164 (+0.53%) |
| Sequential read | 4 | 256 KiB | 16 | 2/2 | IOPS | 22855.4622 | 22857.0286 | +1.5664 (+0.01%) |
| Sequential read | 4 | 1 MiB | 16 | 2/2 | MiB/s | 5712.9297 | 5714.8520 | +1.9223 (+0.03%) |
| Sequential read | 4 | 1 MiB | 16 | 2/2 | P99 (ms) | 11.4033 | 11.3377 | -0.0655 (-0.57%) |
| Sequential read | 4 | 1 MiB | 16 | 2/2 | IOPS | 5709.6656 | 5711.6544 | +1.9888 (+0.03%) |
| Sequential read | 8 | 4 KiB | 16 | 2/2 | MiB/s | 470.0490 | 468.7132 | -1.3359 (-0.28%) |
| Sequential read | 8 | 4 KiB | 16 | 2/2 | P99 (ms) | 1.1551 | 1.1633 | +0.0082 (+0.71%) |
| Sequential read | 8 | 4 KiB | 16 | 2/2 | IOPS | 120324.9528 | 119982.9689 | -341.9839 (-0.28%) |
| Sequential read | 8 | 16 KiB | 16 | 2/2 | MiB/s | 1803.4071 | 1802.4375 | -0.9696 (-0.05%) |
| Sequential read | 8 | 16 KiB | 16 | 2/2 | P99 (ms) | 1.2534 | 1.2370 | -0.0164 (-1.31%) |
| Sequential read | 8 | 16 KiB | 16 | 2/2 | IOPS | 115410.5239 | 115348.4032 | -62.1207 (-0.05%) |
| Sequential read | 8 | 64 KiB | 16 | 2/2 | MiB/s | 5688.6144 | 5687.3959 | -1.2185 (-0.02%) |
| Sequential read | 8 | 64 KiB | 16 | 2/2 | P99 (ms) | 1.4746 | 1.4828 | +0.0082 (+0.56%) |
| Sequential read | 8 | 64 KiB | 16 | 2/2 | IOPS | 91010.2313 | 90990.6686 | -19.5627 (-0.02%) |
| Sequential read | 8 | 256 KiB | 16 | 2/2 | MiB/s | 5715.6804 | 5714.7224 | -0.9580 (-0.02%) |
| Sequential read | 8 | 256 KiB | 16 | 2/2 | P99 (ms) | 5.9310 | 5.9965 | +0.0655 (+1.10%) |
| Sequential read | 8 | 256 KiB | 16 | 2/2 | IOPS | 22855.2246 | 22851.3928 | -3.8318 (-0.02%) |
| Sequential read | 8 | 1 MiB | 16 | 2/2 | MiB/s | 5639.4032 | 5640.0572 | +0.6540 (+0.01%) |
| Sequential read | 8 | 1 MiB | 16 | 2/2 | P99 (ms) | 27.7873 | 27.7873 | +0.0000 (+0.00%) |
| Sequential read | 8 | 1 MiB | 16 | 2/2 | IOPS | 5630.8778 | 5631.5316 | +0.6537 (+0.01%) |
| Sequential read | 16 | 4 KiB | 16 | 2/2 | MiB/s | 470.1530 | 468.6643 | -1.4886 (-0.32%) |
| Sequential read | 16 | 4 KiB | 16 | 2/2 | P99 (ms) | 2.2774 | 2.3593 | +0.0819 (+3.60%) |
| Sequential read | 16 | 4 KiB | 16 | 2/2 | IOPS | 120343.0600 | 119961.9409 | -381.1191 (-0.32%) |
| Sequential read | 16 | 16 KiB | 16 | 2/2 | MiB/s | 1813.9778 | 1815.2130 | +1.2352 (+0.07%) |
| Sequential read | 16 | 16 KiB | 16 | 2/2 | P99 (ms) | 2.3757 | 2.3757 | +0.0000 (+0.00%) |
| Sequential read | 16 | 16 KiB | 16 | 2/2 | IOPS | 116078.5161 | 116157.3678 | +78.8516 (+0.07%) |
| Sequential read | 16 | 64 KiB | 16 | 2/2 | MiB/s | 5686.2003 | 5687.3105 | +1.1102 (+0.02%) |
| Sequential read | 16 | 64 KiB | 16 | 2/2 | P99 (ms) | 2.9000 | 2.9000 | +0.0000 (+0.00%) |
| Sequential read | 16 | 64 KiB | 16 | 2/2 | IOPS | 90962.9741 | 90980.8046 | +17.8305 (+0.02%) |
| Sequential read | 16 | 256 KiB | 16 | 2/2 | MiB/s | 5708.6607 | 5711.8139 | +3.1531 (+0.06%) |
| Sequential read | 16 | 256 KiB | 16 | 2/2 | P99 (ms) | 11.6654 | 11.5999 | -0.0655 (-0.56%) |
| Sequential read | 16 | 256 KiB | 16 | 2/2 | IOPS | 22818.5569 | 22831.1351 | +12.5782 (+0.06%) |
| Sequential read | 16 | 1 MiB | 16 | 2/2 | MiB/s | 5646.1753 | 5647.9619 | +1.7866 (+0.03%) |
| Sequential read | 16 | 1 MiB | 16 | 2/2 | P99 (ms) | 54.7881 | 54.7881 | +0.0000 (+0.00%) |
| Sequential read | 16 | 1 MiB | 16 | 2/2 | IOPS | 5629.1585 | 5630.9111 | +1.7527 (+0.03%) |
| Sequential write | 1 | 4 KiB | 16 | 2/2 | MiB/s | 356.6666 | 353.5958 | -3.0709 (-0.86%) |
| Sequential write | 1 | 4 KiB | 16 | 2/2 | P99 (ms) | 0.2068 | 0.2099 | +0.0031 (+1.49%) |
| Sequential write | 1 | 4 KiB | 16 | 2/2 | IOPS | 91306.3925 | 90520.3122 | -786.0803 (-0.86%) |
| Sequential write | 1 | 16 KiB | 16 | 2/2 | MiB/s | 1358.3080 | 1344.7065 | -13.6014 (-1.00%) |
| Sequential write | 1 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.2212 | 0.2243 | +0.0031 (+1.39%) |
| Sequential write | 1 | 16 KiB | 16 | 2/2 | IOPS | 86931.6089 | 86061.0836 | -870.5254 (-1.00%) |
| Sequential write | 1 | 64 KiB | 16 | 2/2 | MiB/s | 4166.9524 | 4099.9225 | -67.0299 (-1.61%) |
| Sequential write | 1 | 64 KiB | 16 | 2/2 | P99 (ms) | 0.2867 | 0.2908 | +0.0041 (+1.43%) |
| Sequential write | 1 | 64 KiB | 16 | 2/2 | IOPS | 66671.0047 | 65598.6268 | -1072.3780 (-1.61%) |
| Sequential write | 1 | 256 KiB | 16 | 2/2 | MiB/s | 6309.8877 | 6306.9962 | -2.8915 (-0.05%) |
| Sequential write | 1 | 256 KiB | 16 | 2/2 | P99 (ms) | 0.9667 | 0.9462 | -0.0205 (-2.12%) |
| Sequential write | 1 | 256 KiB | 16 | 2/2 | IOPS | 25239.2840 | 25227.9515 | -11.3326 (-0.04%) |
| Sequential write | 1 | 1 MiB | 16 | 2/2 | MiB/s | 6325.5349 | 6326.6347 | +1.0998 (+0.02%) |
| Sequential write | 1 | 1 MiB | 16 | 2/2 | P99 (ms) | 2.7361 | 2.7525 | +0.0164 (+0.60%) |
| Sequential write | 1 | 1 MiB | 16 | 2/2 | IOPS | 6325.4349 | 6326.6013 | +1.1664 (+0.02%) |
| Sequential write | 2 | 4 KiB | 16 | 2/2 | MiB/s | 385.8399 | 385.9243 | +0.0844 (+0.02%) |
| Sequential write | 2 | 4 KiB | 16 | 2/2 | P99 (ms) | 0.3686 | 0.3645 | -0.0041 (-1.11%) |
| Sequential write | 2 | 4 KiB | 16 | 2/2 | IOPS | 98773.6151 | 98795.2552 | +21.6401 (+0.02%) |
| Sequential write | 2 | 16 KiB | 16 | 2/2 | MiB/s | 1468.2818 | 1469.0625 | +0.7807 (+0.05%) |
| Sequential write | 2 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.3871 | 0.3830 | -0.0041 (-1.06%) |
| Sequential write | 2 | 16 KiB | 16 | 2/2 | IOPS | 93968.7354 | 94018.6321 | +49.8967 (+0.05%) |
| Sequential write | 2 | 64 KiB | 16 | 4/4 | MiB/s | 4382.8416 | 4401.5365 | +18.6948 (+0.43%) |
| Sequential write | 2 | 64 KiB | 16 | 4/4 | P99 (ms) | 0.5366 | 0.5268 | -0.0097 (-1.81%) |
| Sequential write | 2 | 64 KiB | 16 | 4/4 | IOPS | 70124.2331 | 70423.3505 | +299.1173 (+0.43%) |
| Sequential write | 2 | 256 KiB | 16 | 2/2 | MiB/s | 6343.5875 | 6339.4631 | -4.1244 (-0.07%) |
| Sequential write | 2 | 256 KiB | 16 | 2/2 | P99 (ms) | 1.7121 | 1.7121 | +0.0000 (+0.00%) |
| Sequential write | 2 | 256 KiB | 16 | 2/2 | IOPS | 25373.1836 | 25356.7191 | -16.4645 (-0.06%) |
| Sequential write | 2 | 1 MiB | 16 | 2/2 | MiB/s | 6279.5068 | 6284.7480 | +5.2412 (+0.08%) |
| Sequential write | 2 | 1 MiB | 16 | 2/2 | P99 (ms) | 5.8655 | 5.7672 | -0.0983 (-1.68%) |
| Sequential write | 2 | 1 MiB | 16 | 2/2 | IOPS | 6278.2739 | 6283.6150 | +5.3411 (+0.09%) |
| Sequential write | 4 | 4 KiB | 16 | 2/2 | MiB/s | 392.8114 | 393.1087 | +0.2973 (+0.08%) |
| Sequential write | 4 | 4 KiB | 16 | 2/2 | P99 (ms) | 0.6963 | 0.6922 | -0.0041 (-0.59%) |
| Sequential write | 4 | 4 KiB | 16 | 2/2 | IOPS | 100556.4925 | 100632.4675 | +75.9750 (+0.08%) |
| Sequential write | 4 | 16 KiB | 16 | 2/2 | MiB/s | 1482.4706 | 1484.9333 | +2.4627 (+0.17%) |
| Sequential write | 4 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.7496 | 0.7455 | -0.0041 (-0.55%) |
| Sequential write | 4 | 16 KiB | 16 | 2/2 | IOPS | 94874.6500 | 95032.2957 | +157.6456 (+0.17%) |
| Sequential write | 4 | 64 KiB | 16 | 2/2 | MiB/s | 4411.1904 | 4411.6163 | +0.4259 (+0.01%) |
| Sequential write | 4 | 64 KiB | 16 | 2/2 | P99 (ms) | 1.0977 | 1.1059 | +0.0082 (+0.75%) |
| Sequential write | 4 | 64 KiB | 16 | 2/2 | IOPS | 70575.6809 | 70582.5612 | +6.8803 (+0.01%) |
| Sequential write | 4 | 256 KiB | 16 | 2/2 | MiB/s | 6326.7347 | 6330.7005 | +3.9659 (+0.06%) |
| Sequential write | 4 | 256 KiB | 16 | 2/2 | P99 (ms) | 3.3915 | 3.3260 | -0.0655 (-1.93%) |
| Sequential write | 4 | 256 KiB | 16 | 2/2 | IOPS | 25303.6393 | 25319.4028 | +15.7635 (+0.06%) |
| Sequential write | 4 | 1 MiB | 16 | 2/2 | MiB/s | 6149.2338 | 6157.6282 | +8.3944 (+0.14%) |
| Sequential write | 4 | 1 MiB | 16 | 2/2 | P99 (ms) | 12.9761 | 13.2383 | +0.2621 (+2.02%) |
| Sequential write | 4 | 1 MiB | 16 | 2/2 | IOPS | 6145.8694 | 6154.0306 | +8.1612 (+0.13%) |
| Sequential write | 8 | 4 KiB | 16 | 2/2 | MiB/s | 393.9750 | 394.0262 | +0.0512 (+0.01%) |
| Sequential write | 8 | 4 KiB | 16 | 2/2 | P99 (ms) | 1.3681 | 1.3681 | +0.0000 (+0.00%) |
| Sequential write | 8 | 4 KiB | 16 | 2/2 | IOPS | 100849.8905 | 100863.0971 | +13.2066 (+0.01%) |
| Sequential write | 8 | 16 KiB | 16 | 2/2 | MiB/s | 1497.2083 | 1490.9429 | -6.2655 (-0.42%) |
| Sequential write | 8 | 16 KiB | 16 | 2/2 | P99 (ms) | 1.4828 | 1.4828 | +0.0000 (+0.00%) |
| Sequential write | 8 | 16 KiB | 16 | 2/2 | IOPS | 95813.7355 | 95412.5783 | -401.1572 (-0.42%) |
| Sequential write | 8 | 64 KiB | 16 | 2/2 | MiB/s | 4423.8438 | 4424.6008 | +0.7570 (+0.02%) |
| Sequential write | 8 | 64 KiB | 16 | 2/2 | P99 (ms) | 2.1627 | 2.1627 | +0.0000 (+0.00%) |
| Sequential write | 8 | 64 KiB | 16 | 2/2 | IOPS | 70773.8029 | 70785.8808 | +12.0778 (+0.02%) |
| Sequential write | 8 | 256 KiB | 16 | 2/2 | MiB/s | 6292.3109 | 6287.4864 | -4.8245 (-0.08%) |
| Sequential write | 8 | 256 KiB | 16 | 2/2 | P99 (ms) | 6.6519 | 6.4553 | -0.1966 (-2.96%) |
| Sequential write | 8 | 256 KiB | 16 | 2/2 | IOPS | 25161.6461 | 25142.3482 | -19.2979 (-0.08%) |
| Sequential write | 8 | 1 MiB | 16 | 4/4 | MiB/s | 6074.1882 | 6076.8218 | +2.6336 (+0.04%) |
| Sequential write | 8 | 1 MiB | 16 | 4/4 | P99 (ms) | 26.2144 | 26.3455 | +0.1311 (+0.50%) |
| Sequential write | 8 | 1 MiB | 16 | 4/4 | IOPS | 6065.6619 | 6068.2952 | +2.6333 (+0.04%) |
| Sequential write | 16 | 4 KiB | 16 | 2/2 | MiB/s | 393.3907 | 393.0735 | -0.3172 (-0.08%) |
| Sequential write | 16 | 4 KiB | 16 | 2/2 | P99 (ms) | 2.7361 | 2.7361 | +0.0000 (+0.00%) |
| Sequential write | 16 | 4 KiB | 16 | 2/2 | IOPS | 100691.8950 | 100610.6908 | -81.2042 (-0.08%) |
| Sequential write | 16 | 16 KiB | 16 | 2/2 | MiB/s | 1490.2822 | 1489.3871 | -0.8950 (-0.06%) |
| Sequential write | 16 | 16 KiB | 16 | 2/2 | P99 (ms) | 2.9819 | 2.9655 | -0.0164 (-0.55%) |
| Sequential write | 16 | 16 KiB | 16 | 2/2 | IOPS | 95361.7943 | 95304.4470 | -57.3473 (-0.06%) |
| Sequential write | 16 | 64 KiB | 16 | 2/2 | MiB/s | 4422.6984 | 4424.9558 | +2.2575 (+0.05%) |
| Sequential write | 16 | 64 KiB | 16 | 2/2 | P99 (ms) | 4.0796 | 4.0632 | -0.0164 (-0.40%) |
| Sequential write | 16 | 64 KiB | 16 | 2/2 | IOPS | 70746.8453 | 70783.0984 | +36.2531 (+0.05%) |
| Sequential write | 16 | 256 KiB | 16 | 2/2 | MiB/s | 6116.5390 | 6120.2243 | +3.6853 (+0.06%) |
| Sequential write | 16 | 256 KiB | 16 | 2/2 | P99 (ms) | 13.1727 | 13.2383 | +0.0655 (+0.50%) |
| Sequential write | 16 | 256 KiB | 16 | 2/2 | IOPS | 24449.8668 | 24464.7085 | +14.8418 (+0.06%) |
| Sequential write | 16 | 1 MiB | 16 | 2/2 | MiB/s | 6078.0376 | 6078.2296 | +0.1921 (+0.00%) |
| Sequential write | 16 | 1 MiB | 16 | 2/2 | P99 (ms) | 50.5938 | 50.5938 | +0.0000 (+0.00%) |
| Sequential write | 16 | 1 MiB | 16 | 2/2 | IOPS | 6060.9845 | 6061.1783 | +0.1938 (+0.00%) |
| Random read | 1 | 4 KiB | 16 | 2/2 | MiB/s | 364.3483 | 375.0802 | +10.7319 (+2.95%) |
| Random read | 1 | 4 KiB | 16 | 2/2 | P99 (ms) | 0.2161 | 0.2058 | -0.0102 (-4.74%) |
| Random read | 1 | 4 KiB | 16 | 2/2 | IOPS | 93273.1219 | 96020.3292 | +2747.2074 (+2.95%) |
| Random read | 1 | 16 KiB | 16 | 2/2 | MiB/s | 1430.8666 | 1416.4967 | -14.3699 (-1.00%) |
| Random read | 1 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.2089 | 0.2079 | -0.0010 (-0.49%) |
| Random read | 1 | 16 KiB | 16 | 2/2 | IOPS | 91575.2283 | 90655.6896 | -919.5387 (-1.00%) |
| Random read | 1 | 64 KiB | 16 | 2/2 | MiB/s | 5395.6702 | 5370.2733 | -25.3969 (-0.47%) |
| Random read | 1 | 64 KiB | 16 | 2/2 | P99 (ms) | 0.2222 | 0.2212 | -0.0010 (-0.46%) |
| Random read | 1 | 64 KiB | 16 | 2/2 | IOPS | 86330.5226 | 85924.1061 | -406.4165 (-0.47%) |
| Random read | 1 | 256 KiB | 16 | 2/2 | MiB/s | 5715.4773 | 5714.1786 | -1.2987 (-0.02%) |
| Random read | 1 | 256 KiB | 16 | 2/2 | P99 (ms) | 0.7291 | 0.7373 | +0.0082 (+1.12%) |
| Random read | 1 | 256 KiB | 16 | 2/2 | IOPS | 22861.8759 | 22856.6477 | -5.2282 (-0.02%) |
| Random read | 1 | 1 MiB | 16 | 2/2 | MiB/s | 5714.1238 | 5714.3905 | +0.2666 (+0.00%) |
| Random read | 1 | 1 MiB | 16 | 2/2 | P99 (ms) | 2.7034 | 2.7197 | +0.0164 (+0.61%) |
| Random read | 1 | 1 MiB | 16 | 2/2 | IOPS | 5714.1238 | 5714.2905 | +0.1666 (+0.00%) |
| Random read | 2 | 4 KiB | 16 | 2/2 | MiB/s | 411.4372 | 411.0444 | -0.3928 (-0.10%) |
| Random read | 2 | 4 KiB | 16 | 2/2 | P99 (ms) | 0.3809 | 0.3789 | -0.0020 (-0.54%) |
| Random read | 2 | 4 KiB | 16 | 2/2 | IOPS | 105326.6683 | 105226.0365 | -100.6317 (-0.10%) |
| Random read | 2 | 16 KiB | 16 | 2/2 | MiB/s | 1615.8705 | 1615.7899 | -0.0806 (-0.00%) |
| Random read | 2 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.3625 | 0.3625 | +0.0000 (+0.00%) |
| Random read | 2 | 16 KiB | 16 | 2/2 | IOPS | 103414.5114 | 103409.4189 | -5.0925 (-0.00%) |
| Random read | 2 | 64 KiB | 16 | 2/2 | MiB/s | 5686.5501 | 5688.6728 | +2.1227 (+0.04%) |
| Random read | 2 | 64 KiB | 16 | 2/2 | P99 (ms) | 0.4076 | 0.4116 | +0.0041 (+1.01%) |
| Random read | 2 | 64 KiB | 16 | 2/2 | IOPS | 90983.4344 | 91017.4643 | +34.0299 (+0.04%) |
| Random read | 2 | 256 KiB | 16 | 2/2 | MiB/s | 5714.1714 | 5714.3548 | +0.1833 (+0.00%) |
| Random read | 2 | 256 KiB | 16 | 2/2 | P99 (ms) | 1.4991 | 1.4909 | -0.0082 (-0.55%) |
| Random read | 2 | 256 KiB | 16 | 2/2 | IOPS | 22855.5526 | 22856.2858 | +0.7332 (+0.00%) |
| Random read | 2 | 1 MiB | 16 | 2/2 | MiB/s | 5714.5475 | 5714.4809 | -0.0666 (-0.00%) |
| Random read | 2 | 1 MiB | 16 | 2/2 | P99 (ms) | 5.5378 | 5.5378 | +0.0000 (+0.00%) |
| Random read | 2 | 1 MiB | 16 | 2/2 | IOPS | 5713.3480 | 5713.3147 | -0.0333 (-0.00%) |
| Random read | 4 | 4 KiB | 16 | 2/2 | MiB/s | 424.4797 | 423.4364 | -1.0433 (-0.25%) |
| Random read | 4 | 4 KiB | 16 | 2/2 | P99 (ms) | 0.7004 | 0.7004 | -0.0000 (-0.00%) |
| Random read | 4 | 4 KiB | 16 | 2/2 | IOPS | 108663.4364 | 108396.3805 | -267.0559 (-0.25%) |
| Random read | 4 | 16 KiB | 16 | 2/2 | MiB/s | 1682.5125 | 1677.7878 | -4.7248 (-0.28%) |
| Random read | 4 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.7496 | 0.7496 | +0.0000 (+0.00%) |
| Random read | 4 | 16 KiB | 16 | 2/2 | IOPS | 107677.3679 | 107375.1167 | -302.2512 (-0.28%) |
| Random read | 4 | 64 KiB | 16 | 2/2 | MiB/s | 5689.0956 | 5690.2331 | +1.1374 (+0.02%) |
| Random read | 4 | 64 KiB | 16 | 2/2 | P99 (ms) | 0.7660 | 0.7700 | +0.0041 (+0.53%) |
| Random read | 4 | 64 KiB | 16 | 2/2 | IOPS | 91022.1640 | 91040.3293 | +18.1653 (+0.02%) |
| Random read | 4 | 256 KiB | 16 | 2/2 | MiB/s | 5715.1570 | 5715.0986 | -0.0583 (-0.00%) |
| Random read | 4 | 256 KiB | 16 | 2/2 | P99 (ms) | 2.9327 | 2.9327 | +0.0000 (+0.00%) |
| Random read | 4 | 256 KiB | 16 | 2/2 | IOPS | 22857.2952 | 22857.0952 | -0.2000 (-0.00%) |
| Random read | 4 | 1 MiB | 16 | 2/2 | MiB/s | 5715.0185 | 5715.4420 | +0.4235 (+0.01%) |
| Random read | 4 | 1 MiB | 16 | 2/2 | P99 (ms) | 11.3377 | 11.4033 | +0.0655 (+0.58%) |
| Random read | 4 | 1 MiB | 16 | 2/2 | IOPS | 5711.7876 | 5712.1777 | +0.3901 (+0.01%) |
| Random read | 8 | 4 KiB | 16 | 2/2 | MiB/s | 421.6159 | 422.2195 | +0.6036 (+0.14%) |
| Random read | 8 | 4 KiB | 16 | 2/2 | P99 (ms) | 1.3189 | 1.3107 | -0.0082 (-0.62%) |
| Random read | 8 | 4 KiB | 16 | 2/2 | IOPS | 107926.0432 | 108080.6559 | +154.6127 (+0.14%) |
| Random read | 8 | 16 KiB | 16 | 2/2 | MiB/s | 1677.1529 | 1675.3178 | -1.8352 (-0.11%) |
| Random read | 8 | 16 KiB | 16 | 2/2 | P99 (ms) | 1.3517 | 1.3517 | +0.0000 (+0.00%) |
| Random read | 8 | 16 KiB | 16 | 2/2 | IOPS | 107330.2560 | 107212.6716 | -117.5843 (-0.11%) |
| Random read | 8 | 64 KiB | 16 | 2/2 | MiB/s | 5689.1685 | 5688.9811 | -0.1875 (-0.00%) |
| Random read | 8 | 64 KiB | 16 | 2/2 | P99 (ms) | 1.4828 | 1.4828 | +0.0000 (+0.00%) |
| Random read | 8 | 64 KiB | 16 | 2/2 | IOPS | 91018.9308 | 91016.1978 | -2.7330 (-0.00%) |
| Random read | 8 | 256 KiB | 16 | 2/2 | MiB/s | 5714.6558 | 5715.2889 | +0.6331 (+0.01%) |
| Random read | 8 | 256 KiB | 16 | 2/2 | P99 (ms) | 5.7672 | 5.7344 | -0.0328 (-0.57%) |
| Random read | 8 | 256 KiB | 16 | 2/2 | IOPS | 22851.0596 | 22853.6585 | +2.5990 (+0.01%) |
| Random read | 8 | 1 MiB | 16 | 2/2 | MiB/s | 5637.5958 | 5639.3033 | +1.7075 (+0.03%) |
| Random read | 8 | 1 MiB | 16 | 2/2 | P99 (ms) | 27.7873 | 27.9183 | +0.1311 (+0.47%) |
| Random read | 8 | 1 MiB | 16 | 2/2 | IOPS | 5629.0710 | 5630.7779 | +1.7070 (+0.03%) |
| Random read | 16 | 4 KiB | 16 | 2/2 | MiB/s | 421.0976 | 421.7281 | +0.6306 (+0.15%) |
| Random read | 16 | 4 KiB | 16 | 2/2 | P99 (ms) | 2.5887 | 2.5723 | -0.0164 (-0.63%) |
| Random read | 16 | 4 KiB | 16 | 2/2 | IOPS | 107784.8430 | 107946.4062 | +161.5632 (+0.15%) |
| Random read | 16 | 16 KiB | 16 | 2/2 | MiB/s | 1684.3570 | 1682.4501 | -1.9069 (-0.11%) |
| Random read | 16 | 16 KiB | 16 | 2/2 | P99 (ms) | 2.5723 | 2.5723 | +0.0000 (+0.00%) |
| Random read | 16 | 16 KiB | 16 | 2/2 | IOPS | 107782.6847 | 107660.5074 | -122.1772 (-0.11%) |
| Random read | 16 | 64 KiB | 16 | 2/2 | MiB/s | 5685.6108 | 5687.1126 | +1.5018 (+0.03%) |
| Random read | 16 | 64 KiB | 16 | 2/2 | P99 (ms) | 2.9000 | 2.9000 | +0.0000 (+0.00%) |
| Random read | 16 | 64 KiB | 16 | 2/2 | IOPS | 90953.4093 | 90977.6378 | +24.2285 (+0.03%) |
| Random read | 16 | 256 KiB | 16 | 2/2 | MiB/s | 5710.2734 | 5711.7056 | +1.4322 (+0.03%) |
| Random read | 16 | 256 KiB | 16 | 2/2 | P99 (ms) | 11.5343 | 11.5343 | +0.0000 (+0.00%) |
| Random read | 16 | 256 KiB | 16 | 2/2 | IOPS | 22824.8068 | 22830.7687 | +5.9619 (+0.03%) |
| Random read | 16 | 1 MiB | 16 | 2/2 | MiB/s | 5646.0970 | 5646.8414 | +0.7444 (+0.01%) |
| Random read | 16 | 1 MiB | 16 | 2/2 | P99 (ms) | 55.0502 | 54.7881 | -0.2621 (-0.48%) |
| Random read | 16 | 1 MiB | 16 | 2/2 | IOPS | 5629.0462 | 5629.7912 | +0.7450 (+0.01%) |
| Random write | 1 | 4 KiB | 16 | 4/4 | MiB/s | 333.7132 | 332.0999 | -1.6133 (-0.48%) |
| Random write | 1 | 4 KiB | 16 | 4/4 | P99 (ms) | 0.2273 | 0.2284 | +0.0010 (+0.45%) |
| Random write | 1 | 4 KiB | 16 | 4/4 | IOPS | 85430.3988 | 85017.3653 | -413.0335 (-0.48%) |
| Random write | 1 | 16 KiB | 16 | 2/2 | MiB/s | 1262.8336 | 1256.0751 | -6.7585 (-0.54%) |
| Random write | 1 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.2396 | 0.2406 | +0.0010 (+0.43%) |
| Random write | 1 | 16 KiB | 16 | 2/2 | IOPS | 80821.2490 | 80388.6408 | -432.6082 (-0.54%) |
| Random write | 1 | 64 KiB | 16 | 2/2 | MiB/s | 4338.5829 | 4311.8416 | -26.7412 (-0.62%) |
| Random write | 1 | 64 KiB | 16 | 2/2 | P99 (ms) | 0.2785 | 0.2785 | +0.0000 (+0.00%) |
| Random write | 1 | 64 KiB | 16 | 2/2 | IOPS | 69417.0590 | 68989.3328 | -427.7262 (-0.62%) |
| Random write | 1 | 256 KiB | 16 | 2/2 | MiB/s | 6309.7877 | 6307.9025 | -1.8852 (-0.03%) |
| Random write | 1 | 256 KiB | 16 | 2/2 | P99 (ms) | 0.9380 | 0.9421 | +0.0041 (+0.44%) |
| Random write | 1 | 256 KiB | 16 | 2/2 | IOPS | 25239.0507 | 25231.5434 | -7.5074 (-0.03%) |
| Random write | 1 | 1 MiB | 16 | 2/2 | MiB/s | 6320.6466 | 6325.7125 | +5.0658 (+0.08%) |
| Random write | 1 | 1 MiB | 16 | 2/2 | P99 (ms) | 2.7197 | 2.6870 | -0.0328 (-1.20%) |
| Random write | 1 | 1 MiB | 16 | 2/2 | IOPS | 6320.5800 | 6325.6791 | +5.0992 (+0.08%) |
| Random write | 2 | 4 KiB | 16 | 2/2 | MiB/s | 357.4570 | 357.4361 | -0.0209 (-0.01%) |
| Random write | 2 | 4 KiB | 16 | 2/2 | P99 (ms) | 0.4096 | 0.4035 | -0.0061 (-1.50%) |
| Random write | 2 | 4 KiB | 16 | 2/2 | IOPS | 91507.7001 | 91502.3489 | -5.3511 (-0.01%) |
| Random write | 2 | 16 KiB | 16 | 2/2 | MiB/s | 1349.1687 | 1348.6040 | -0.5647 (-0.04%) |
| Random write | 2 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.4239 | 0.4239 | +0.0000 (+0.00%) |
| Random write | 2 | 16 KiB | 16 | 2/2 | IOPS | 86345.5664 | 86309.4254 | -36.1410 (-0.04%) |
| Random write | 2 | 64 KiB | 16 | 2/2 | MiB/s | 4656.4437 | 4656.2083 | -0.2354 (-0.01%) |
| Random write | 2 | 64 KiB | 16 | 2/2 | P99 (ms) | 0.5120 | 0.5140 | +0.0020 (+0.40%) |
| Random write | 2 | 64 KiB | 16 | 2/2 | IOPS | 74501.7665 | 74498.1336 | -3.6330 (-0.00%) |
| Random write | 2 | 256 KiB | 16 | 2/2 | MiB/s | 6348.9234 | 6350.4150 | +1.4916 (+0.02%) |
| Random write | 2 | 256 KiB | 16 | 2/2 | P99 (ms) | 1.6794 | 1.6712 | -0.0082 (-0.49%) |
| Random write | 2 | 256 KiB | 16 | 2/2 | IOPS | 25394.5272 | 25400.5603 | +6.0331 (+0.02%) |
| Random write | 2 | 1 MiB | 16 | 2/2 | MiB/s | 6311.5190 | 6324.0704 | +12.5514 (+0.20%) |
| Random write | 2 | 1 MiB | 16 | 2/2 | P99 (ms) | 6.0621 | 6.2259 | +0.1638 (+2.70%) |
| Random write | 2 | 1 MiB | 16 | 2/2 | IOPS | 6310.3195 | 6322.9042 | +12.5848 (+0.20%) |
| Random write | 4 | 4 KiB | 16 | 2/2 | MiB/s | 364.0369 | 363.7283 | -0.3086 (-0.08%) |
| Random write | 4 | 4 KiB | 16 | 2/2 | P99 (ms) | 0.7660 | 0.7660 | +0.0000 (+0.00%) |
| Random write | 4 | 4 KiB | 16 | 2/2 | IOPS | 93190.1145 | 93111.1185 | -78.9959 (-0.08%) |
| Random write | 4 | 16 KiB | 16 | 2/2 | MiB/s | 1406.4859 | 1408.3638 | +1.8779 (+0.13%) |
| Random write | 4 | 16 KiB | 16 | 2/2 | P99 (ms) | 0.7741 | 0.7741 | +0.0000 (+0.00%) |
| Random write | 4 | 16 KiB | 16 | 2/2 | IOPS | 90011.7343 | 90131.8860 | +120.1517 (+0.13%) |
| Random write | 4 | 64 KiB | 16 | 2/2 | MiB/s | 4722.2891 | 4724.0576 | +1.7685 (+0.04%) |
| Random write | 4 | 64 KiB | 16 | 2/2 | P99 (ms) | 0.9871 | 0.9871 | +0.0000 (+0.00%) |
| Random write | 4 | 64 KiB | 16 | 2/2 | IOPS | 75553.3929 | 75581.5225 | +28.1296 (+0.04%) |
| Random write | 4 | 256 KiB | 16 | 2/2 | MiB/s | 6332.5668 | 6333.1417 | +0.5749 (+0.01%) |
| Random write | 4 | 256 KiB | 16 | 2/2 | P99 (ms) | 3.2276 | 3.2604 | +0.0328 (+1.02%) |
| Random write | 4 | 256 KiB | 16 | 2/2 | IOPS | 25326.6680 | 25329.3008 | +2.6328 (+0.01%) |
| Random write | 4 | 1 MiB | 16 | 2/2 | MiB/s | 6183.7442 | 6182.5783 | -1.1659 (-0.02%) |
| Random write | 4 | 1 MiB | 16 | 2/2 | P99 (ms) | 13.9592 | 13.8936 | -0.0655 (-0.47%) |
| Random write | 4 | 1 MiB | 16 | 2/2 | IOPS | 6180.3797 | 6179.2805 | -1.0993 (-0.02%) |
| Random write | 8 | 4 KiB | 16 | 2/2 | MiB/s | 364.1953 | 363.9291 | -0.2662 (-0.07%) |
| Random write | 8 | 4 KiB | 16 | 2/2 | P99 (ms) | 1.5155 | 1.5155 | +0.0000 (+0.00%) |
| Random write | 8 | 4 KiB | 16 | 2/2 | IOPS | 93226.4698 | 93158.2789 | -68.1909 (-0.07%) |
| Random write | 8 | 16 KiB | 16 | 2/2 | MiB/s | 1380.3743 | 1379.9669 | -0.4074 (-0.03%) |
| Random write | 8 | 16 KiB | 16 | 2/2 | P99 (ms) | 1.5892 | 1.5811 | -0.0082 (-0.52%) |
| Random write | 8 | 16 KiB | 16 | 2/2 | IOPS | 88336.2885 | 88310.2819 | -26.0066 (-0.03%) |
| Random write | 8 | 64 KiB | 16 | 2/2 | MiB/s | 4753.2474 | 4756.0384 | +2.7910 (+0.06%) |
| Random write | 8 | 64 KiB | 16 | 2/2 | P99 (ms) | 1.8760 | 1.8760 | +0.0000 (+0.00%) |
| Random write | 8 | 64 KiB | 16 | 2/2 | IOPS | 76044.3270 | 76089.0163 | +44.6893 (+0.06%) |
| Random write | 8 | 256 KiB | 16 | 2/2 | MiB/s | 6296.7746 | 6302.3492 | +5.5747 (+0.09%) |
| Random write | 8 | 256 KiB | 16 | 2/2 | P99 (ms) | 6.1604 | 6.0948 | -0.0655 (-1.06%) |
| Random write | 8 | 256 KiB | 16 | 2/2 | IOPS | 25179.5343 | 25201.7994 | +22.2651 (+0.09%) |
| Random write | 8 | 1 MiB | 16 | 2/2 | MiB/s | 6093.1921 | 6086.5974 | -6.5947 (-0.11%) |
| Random write | 8 | 1 MiB | 16 | 2/2 | P99 (ms) | 26.7387 | 27.0008 | +0.2621 (+0.98%) |
| Random write | 8 | 1 MiB | 16 | 2/2 | IOPS | 6084.6656 | 6078.0709 | -6.5947 (-0.11%) |
| Random write | 16 | 4 KiB | 16 | 2/2 | MiB/s | 364.6078 | 364.7121 | +0.1043 (+0.03%) |
| Random write | 16 | 4 KiB | 16 | 2/2 | P99 (ms) | 3.0310 | 3.0638 | +0.0328 (+1.08%) |
| Random write | 16 | 4 KiB | 16 | 2/2 | IOPS | 93323.4766 | 93350.2633 | +26.7866 (+0.03%) |
| Random write | 16 | 16 KiB | 16 | 2/2 | MiB/s | 1381.4819 | 1383.6548 | +2.1729 (+0.16%) |
| Random write | 16 | 16 KiB | 16 | 2/2 | P99 (ms) | 3.1293 | 3.0966 | -0.0328 (-1.05%) |
| Random write | 16 | 16 KiB | 16 | 2/2 | IOPS | 88398.6427 | 88537.7412 | +139.0986 (+0.16%) |
| Random write | 16 | 64 KiB | 16 | 2/2 | MiB/s | 4757.3397 | 4755.8172 | -1.5225 (-0.03%) |
| Random write | 16 | 64 KiB | 16 | 2/2 | P99 (ms) | 3.6209 | 3.6209 | +0.0000 (+0.00%) |
| Random write | 16 | 64 KiB | 16 | 2/2 | IOPS | 76101.1730 | 76076.9800 | -24.1930 (-0.03%) |
| Random write | 16 | 256 KiB | 16 | 2/2 | MiB/s | 6108.6692 | 6112.1631 | +3.4939 (+0.06%) |
| Random write | 16 | 256 KiB | 16 | 2/2 | P99 (ms) | 12.9106 | 12.9106 | +0.0000 (+0.00%) |
| Random write | 16 | 256 KiB | 16 | 2/2 | IOPS | 24418.5210 | 24432.2641 | +13.7431 (+0.06%) |
| Random write | 16 | 1 MiB | 16 | 2/2 | MiB/s | 6091.4208 | 6091.4314 | +0.0106 (+0.00%) |
| Random write | 16 | 1 MiB | 16 | 2/2 | P99 (ms) | 51.6424 | 51.9045 | +0.2621 (+0.51%) |
| Random write | 16 | 1 MiB | 16 | 2/2 | IOPS | 6074.3689 | 6074.3772 | +0.0083 (+0.00%) |

[Effective configuration](https://huatuo.tech/download/blog/2026-12-13-iotracing-fio-benchmark/bench.yaml) · [Commands for each round](https://huatuo.tech/download/blog/2026-12-13-iotracing-fio-benchmark/manifest.json)
