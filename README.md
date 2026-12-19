# Linux A/B Update Lab

A Go updater that stages signed-metadata releases as data in two local directories, resumes interrupted HTTP transfers, and rolls an unhealthy trial back to its last confirmed version. The emulator and fixture origin run on Linux user space and loopback.

## Reproduce the demo and measurements

Install Go 1.23 or newer and Make on Linux or WSL. The first build downloads the pinned Go module. The race checks also use the platform C toolchain.

```sh
make validate
make demo
make compare
make crash-matrix
make validate-system
```

`make validate` runs normal, vet, and race checks, then builds the CLI and executes the demo, a two-pair transfer smoke benchmark, and the process matrices. The standalone compare target runs seven paired trials with a larger fixture. The Make targets write to `results/local/`, which is ignored by Git. Inspect the measured results and reproducing commands in [benchmark-summary.md](benchmark-summary.md).

The demo interrupts a transfer at 128 KiB, then resumes. It updates two canaries out of eight devices, deliberately fails the second canary's health check, and records the resulting rollback and six held devices. A healthy retry confirms the fixture on all eight devices. Review `results/local/demo.json` for each outcome.

### Run the components separately

Start the fixture server from one terminal.

```sh
make build
bin/updatelab publish-fixture -dir .lab/release
bin/updatelab serve -dir .lab/release -listen 127.0.0.1:8765
```

In another terminal, initialize a fresh device using the release's public verifier, attempt a trial with a simulated failure, then retry.

```sh
bin/updatelab init -device .lab/device-01 -verifier .lab/release/fixture-verifier.pub
bin/updatelab update -device .lab/device-01 -origin http://127.0.0.1:8765 -fail-health
bin/updatelab status -device .lab/device-01
bin/updatelab update -device .lab/device-01 -origin http://127.0.0.1:8765
bin/updatelab status -device .lab/device-01
```

A failed health check exits nonzero after marking a rollback. The update command prints attempt and phase events as NDJSON to stderr and the resulting checkpoint and byte counts to stdout. Use `bin/updatelab recover -device .lab/device-01` after an interrupted attempt to inspect or reconcile the durable state. A resumed update can then use the same origin. `-attempts` enables bounded retry after transient artifact transfer failures.

### Run the isolated Linux system validation

`make validate-system` runs four passes through all nine checkpoints. A supervisor waits for the CLI event emitted after the checkpoint operation, sends SIGKILL, and launches new recovery and update processes. Even passes first install a baseline on slot B. The system run also confirms eight successive releases with individually launched HTTPS origins and an ephemeral local certificate, verifies both slots across upgrades, and checks that an untrusted HTTPS endpoint leaves the device unchanged.

Choose a scratch directory on the filesystem you want to evaluate. The suite removes its own temporary fixture trees after each run, including its temporary HTTPS key. `findmnt`, when installed, records the backing mount and filesystem from the actual scratch directory.

```sh
bin/updatelab system-validate -passes 4 -work-dir .lab/system-validation -out results/local
bin/updatelab benchmark -tls -trials 10 -size 16777216 -interrupt-after 6291456 -read-delay 200us \
  -work-dir .lab/system-validation -out results/local
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o bin/updatelab-linux-arm64 ./cmd/updatelab
```

The fixture origin defaults to loopback HTTP. For an HTTPS origin supply PEM files with `serve -tls-cert ... -tls-key ...` and provision the corresponding local public CA file through `update -tls-ca ...`. Release trust and HTTPS connection trust use separate local identities. Standard TLS verification uses the certificate's loopback IP address and validates the supplied trust configuration.

## State and transfer design

```mermaid
stateDiagram-v2
    Confirmed --> Downloading: Verify release note
    Downloading --> Downloading: Persist partial bytes and retry
    Downloading --> Verified: Check signed size and digest
    Verified --> Staged: Sync candidate slot rename
    Staged --> Pending: Record activation intent
    Pending --> Trial: Point emulator at candidate
    Trial --> Confirmed: Health passed and checkpoint committed
    Staged --> RolledBack: Restart before confirmation
    Pending --> RolledBack: Restart before confirmation
    Trial --> RolledBack: Failed health or restart
    RolledBack --> Downloading: Retry
```

- **Trust and download.** Provisioning copies a public verifier into a new device directory. The origin supplies a note signed with Go's maintained [signed note package](https://pkg.go.dev/golang.org/x/mod/sumdb/note). The updater validates the signature, expiration and sequence, applies size limits, and checks the artifact digest before staging. The fixture signer exists in memory while publishing. A new CLI publish creates a new fixture signing identity. Artifact URLs and ETags use the verified digest. A retry resumes only a partial file tied to the same signed release identity and requires the corresponding HTTP 206 and Content-Range.
- **Durable transitions.** The checkpoint is a synced temporary file atomically renamed over `state.json` followed by a directory sync. The candidate payload is synced before the rename from the partial file to the inactive slot. Both sides of the rename are synced. The confirmed slot remains in place until a successful health acknowledgement is reflected in a new checkpoint. An advisory Linux file lock serializes writers to each device.
- **Recovery.** Downloading and verified checkpoints preserve partial work. A verified checkpoint can reuse a matching inactive slot if the updater exited during staging. A restart after staging or trial, but before confirmation, restores the last confirmed slot. A restart after a committed confirmation keeps the new slot. Recovery checks the confirmed payload and repeats safely.

| Failure fixture | Recorded behavior |
|---|---|
| Truncated HTTP response | Preserve synced bytes and request the remaining range on retry |
| Release changes during a partial transfer | Remove the partial and start the new release from zero |
| Simulated capacity limit | Keep the existing checkpoint and leave the active slot alone |
| Competing update | Return busy while the existing process holds the device lock |
| Candidate fails its health check | Restore the confirmed slot and remove the trial payload |
| Candidate exits before durable confirmation | Reconcile from the checkpoint using the process matrix |

Payloads are bounded, inert files. The fixture emulator models activation selection and a health callback. The ext4 run covers process death and relaunch with the Linux kernel still running. Physical power loss, an embedded bootloader, key rotation, and ARM64 execution remain unmeasured.
