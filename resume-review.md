# Resume evidence for Linux Update Systems

## Portfolio wording

- Go/Linux A/B update simulator with signed release validation and resumable HTTP transfers. Used 27.3% fewer artifact bytes than restarting from zero across seven paired 8 MiB interruption trials.
- Directory-backed activation, durable checkpoints, and health-based rollback. Recovered the expected slot in 9/9 process termination scenarios and confirmed every healthy retry.

Source the numbers from [the benchmark](benchmark-summary.md). Keep the simulator qualifier and describe the scope as artifact bytes, not fleet traffic.

The current repository was generated and verified with Codex assistance. The two bullets describe the artifact. To claim direct implementation ownership, implement or extend a recovery transition or test, rerun `make validate` and the reported benchmark, then describe your actual contribution.
