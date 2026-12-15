# Disk encryption

Node and PostgreSQL data disks are LUKS2 volumes, unlocked at boot by Clevis ([design §11.8](../design.md), §13). Kubernetes sees only the opened, mounted filesystem, as a local PersistentVolume: encryption is the host's job, done once per disk before the disk joins the cluster (M4.K1).

LUKS2 protects drives that leave the building: stolen, returned under warranty, decommissioned, or in a powered-off host. It does not protect a running, compromised host, and it can't erase one tenant (backups are encrypted per org for that, design §9.2).

## Settings

| Setting | Value | Why |
|---|---|---|
| Cipher | `aes-xts-plain64`, 512-bit key | AES-256 in XTS; AES-NI or ARMv8 crypto on every supported CPU |
| Sector size | 4096 | Matches NVMe and XFS block size; an eighth of the per-sector work of 512 |
| Workqueues | `no_read_workqueue`, `no_write_workqueue`, stored in the header | dm-crypt's queues cost latency on fast NVMe; kernel 6.10 or later honours the flags on every open |
| Key derivation | argon2id for the passphrase slot | Clevis's own slot holds a random key and uses pbkdf2, which is enough for high entropy |
| Filesystem | XFS | One filesystem under `data_dir`, so the promote rename never crosses devices; fscrypt is ruled out (design §11.8) |
| Unlock | Clevis `sss` over Tang servers and/or the TPM2 | Unattended boots; see below |

Self-encrypting drives may be used as well, never instead.

## Choosing the Clevis policy

- **Tang only** (`--tang URL`, one or more): the disk unlocks only while the host can reach a Tang server. A disk or a whole host taken away from the network can't be opened. The Tang servers' keys are the thing to protect; run at least two, outside the cluster.
- **TPM2 only** (`--tpm2`): bound to the board and the Secure Boot state (PCR 7). A disk on its own is useless, but a stolen whole host still boots and unlocks.
- **Both, threshold 2** (`--tang ... --tpm2 --threshold 2`): needs the board and the network. The strongest, and the one to use for `regulated` deployments.
- **Tang servers, threshold 1 of 2**: survives one Tang server being down.

The passphrase slot is the break-glass path. The provisioning script prints the passphrase once: put it in the vault the runbooks use for other break-glass secrets.

## Provisioning a disk

`deploy/host/luks-provision.sh` formats, binds, opens and makes the filesystem, and with `--mount` adds the `crypttab` and `fstab` entries:

```sh
deploy/host/luks-provision.sh --device /dev/nvme1n1 --name gitdb0 \
    --tang http://tang1.example.com --tang http://tang2.example.com --threshold 1 \
    --mount /mnt/disks
```

It refuses to run without confirmation (`--yes` skips it) and destroys the device's contents. Afterwards `/mnt/disks/gitdb0` is mounted, and local-static-provisioner, pointed at `/mnt/disks`, offers it as a PersistentVolume pinned to this host. The chart's `nodes.storage.storageClassName` names that class.

Check what it did:

```sh
cryptsetup luksDump /dev/nvme1n1 | grep -E 'Flags|sector:|Cipher:|clevis'
#   Flags:       no-read-workqueue no-write-workqueue
#   sector: 4096 [bytes]
#   Cipher:     aes-xts-plain64
clevis luks list -d /dev/nvme1n1
```

Packages: `cryptsetup`, `clevis`, `clevis-luks`, `clevis-systemd` (for unlocking at boot), `clevis-dracut` if the root disk is also encrypted, and `xfsprogs`.

**Rehearsed** in a privileged Fedora 43 container on Docker Desktop's 7.0 kernel, against a loop device and a local Tang server: the header carries the settings above, Clevis unlocks it while Tang answers, and refuses once Tang is stopped. Unlocking at boot through `clevis-luks-askpass` needs a real host and waits for the hardware game day.

## Rotating and retiring

- **A Tang server's key:** add the new key on the server, `clevis luks regen -d DEV -s SLOT` on each host, then remove the old key from the server.
- **The passphrase:** `cryptsetup luksChangeKey`, and update the vault.
- **A disk leaving the fleet:** retire its node first ([Kubernetes](kubernetes.md#node-lifecycle)), then `cryptsetup erase DEV` destroys every keyslot, which makes the data unrecoverable without a long overwrite. Then wipe or destroy the drive by policy.

## PostgreSQL volumes

The same settings and script, for the PostgreSQL hosts' data and WAL volumes (community PostgreSQL has no native TDE). The `--name` and mount point are the database's.
