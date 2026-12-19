# Benchmark and recovery results

## Transfer comparison

Seven paired trials used an 8 MiB fixture and intentionally ended the first HTTP response at 3 MiB. Both strategies verified and confirmed the same fixture. The server paced fixture reads with a 200 μs requested delay and a 32 KiB maximum chunk. Trial order alternated.

| Measurement | Resume with HTTP Range | Restart from zero |
|---|---:|---:|
| Initial attempt received bytes | 3,145,728 | 3,145,728 |
| Retry received bytes | 5,242,880 | 8,388,608 |
| Total received bytes across both attempts | **8,388,608 (8 MiB)** | **11,534,336 (11 MiB)** |
| Median retry duration | 206.3 ms | 322.1 ms |
| Median total duration | **323.3 ms** | **434.6 ms** |
| Total duration range | 300.7–344.0 ms | 421.3–470.6 ms |

Resume used **27.3% fewer artifact bytes** across both attempts in every pair. The median total duration was 25.6% lower in this paced loopback run. These timers include the local device work, including verification, syncing, staging, and confirmation. They measure a local comparison under a fixed interruption and omit transport headers and elapsed time between attempts.

The filesystem was tmpfs under Linux 6.18.64 on an Intel Xeon Platinum 8573C. The Go 1.26.12 process used `GOMAXPROCS=2`. Timing on a persistent filesystem or a real constrained link needs a separate measurement. See [paired trial CSV](results/transfer-benchmark.csv) and [raw run metadata](results/transfer-benchmark.json).

## Process recovery

Each case started from a fresh factory slot A and a 512 KiB release. The CLI exited with code 86 at a named boundary. A separate recovery process read the durable checkpoint before a separate healthy retry.

| Exit checkpoint | Recovery phase | Confirmed slot after recovery | Artifact bytes on retry |
|---|---|---|---:|
| Download checkpoint saved | Downloading | A | 524,288 |
| Interrupted partial transfer synced | Downloading | A | 393,216 |
| Verified checkpoint saved | Verified | A | 0 |
| Slot file renamed | Verified | A | 0 |
| Staged checkpoint saved | Rolled back | A | 524,288 |
| Pending activation saved | Rolled back | A | 524,288 |
| Trial activation saved | Rolled back | A | 524,288 |
| Trial health check passed before commit | Rolled back | A | 524,288 |
| New slot confirmation committed | Confirmed | B | 0 |

All **9 of 9** cases recovered the expected slot and version. A second recovery left the checkpoint generation unchanged in all nine cases. Every healthy retry confirmed slot B. Recovery process duration had a **10.7 ms median** and **6.8–23.5 ms range** across these different phases. See [process recovery evidence](results/crash-matrix.json).

The [8-device demo](results/demo.json) held six devices after its second canary rolled back. On the healthy retry all eight reached v2. A separate [CLI smoke run](results/cli-smoke.json) used an actual server process, observed a failed health check and rollback, and confirmed that a concurrent update process was refused while a first process held the device during trial. The [validation log](results/validation-output.txt) records test, vet, race, demo, and matrix commands.

## Commands

```sh
export GOMAXPROCS=2
make validate
bin/updatelab demo -out results/local
bin/updatelab benchmark -trials 7 -size 8388608 -interrupt-after 3145728 -read-delay 200us -out results/local
bin/updatelab crash-matrix -out results/local
```

For the CLI check, use the component walkthrough in the [README](README.md). Start one update with `-health-delay 1500ms` after the failed trial. When status reports `trial`, issue a second update for the same device. The second process reports a busy device. After the first process confirms, a subsequent update reports the current version with zero new artifact bytes.
