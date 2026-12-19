# Linux A/B Update Lab

A Go updater that stages signed-metadata releases as data in two local directories, resumes interrupted HTTP transfers, and rolls an unhealthy trial back to its last confirmed version. The emulator and fixture origin run on Linux user space and loopback.

## Reproduce the demo and measurements

Install Go 1.23 or newer and Make on Linux or WSL. The first build downloads the pinned Go module. The race checks also use the platform C toolchain.

```sh
make validate
make demo
make compare
make crash-matrix
```

`make validate` runs normal, vet, and race checks, then builds the CLI and executes the demo, a two-pair transfer smoke benchmark, and the process matrix. The standalone compare target runs seven paired trials with a larger fixture. The Make targets write to `results/local/`, which is ignored by Git. Inspect [benchmark-summary.md](benchmark-summary.md) and the committed [results](results/) for a measured run.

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

The default fixture origin uses HTTP on a literal loopback address. The client also accepts loopback HTTPS and uses the system TLS verification configuration. Payloads are bounded, inert files. The fixture emulator models an activation selection and a health callback. It has no production bootloader, updater trust lifecycle, or physical power-loss test. The process matrix exercises exits at named boundaries on the reported filesystem.
