# Summary

[GitDB Design](design.md)

- [Build Plan](plan.md)
  - [M0 — Foundations](milestones/m0-foundations.md)
  - [M1 — Push and fetch over HTTPS](milestones/m1-push-fetch.md)
  - [M2 — Failure handling](milestones/m2-failure-handling.md)
  - [M3 — Protocol, identity and maintenance](milestones/m3-protocol-identity-maintenance.md)
  - [M4 — Production readiness](milestones/m4-production-readiness.md)
    - [Game day rehearsal, 2026-12-13](gameday-2026-12-13.md)
  - [M5 — Public git API for the forge](milestones/m5-public-api.md)
  - [M6 — Forge follow-ups](milestones/m6-forge-followups.md)
- [Implementation language](language-evaluation.md)
- [Spike: router tee, Go vs Rust](spike-router-tee.md)

# Operating

- [CI and workload identity](ops/federated-identity.md)
- [Secret scanning](ops/secret-scanning.md)
- [Repository maintenance](ops/maintenance.md)
- [Disk loss and write quorum](ops/disk-loss.md)
- [Repo incarnations](ops/repo-incarnation.md)
- [Backup and restore](ops/backup-restore.md)
- [PostgreSQL PITR](ops/pg-pitr.md)
- [Erasure](ops/erasure.md)
- [Kubernetes](ops/kubernetes.md)
- [Disk encryption](ops/disk-encryption.md)
- [Nodes, routers and the reconciler](ops/nodes-and-routers.md)
- [Keys and certificates](ops/keys-and-certificates.md)
- [Monitoring](ops/monitoring.md)
- [Runbooks](ops/runbooks.md)

# Security

- [Threat model](security/threat-model.md)
- [Fuzzing and dependency audit](security/audit.md)

# Research

- [Data protection](research/data-protection/report.md)
  - [Data classification](research/data-protection/notes/classification.md)
  - [Encryption at rest](research/data-protection/notes/encryption_at_rest.md)
  - [Field encryption and keys](research/data-protection/notes/field_encryption_keys.md)
  - [PostgreSQL RLS](research/data-protection/notes/postgres_rls.md)
  - [Secret scanning](research/data-protection/notes/secret_scanning.md)
- [Storage I/O](research/storage-io/report.md)
