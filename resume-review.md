# Resume evidence for Linux Update Systems

## Portfolio wording

- Go/Linux A/B update simulator with signed release validation and resumable HTTPS transfers. Used 27.3% fewer artifact bytes than restarting from zero across 10 paired 16 MiB interruption trials.
- Durable checkpoints and health-based rollback on block-backed ext4. Recovered the expected slot in 36/36 external SIGKILL cases with both starting slots represented.

Source the numbers from [the benchmark](benchmark-summary.md). Keep the simulator qualifier and describe the scope as artifact bytes and process recovery.

The current repository was generated and verified with Codex assistance. The two bullets describe the artifact. To claim direct implementation ownership, implement or extend a recovery transition or test, rerun `make validate` and the reported benchmark, then describe your actual contribution.
