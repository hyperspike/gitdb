#!/usr/bin/env bash
# Encrypt a node or PostgreSQL data disk with LUKS2 and bind it to Clevis, so the host unlocks
# it at boot without a person (design §11.8, §13; M4.K1). Run once per device, as root, on the
# host, before Kubernetes uses the disk.
#
#   deploy/host/luks-provision.sh --device /dev/nvme1n1 --name gitdb0 \
#       --tang http://tang1.example.com --tang http://tang2.example.com --tpm2 --threshold 2
#
# What it does:
#   1. luksFormat: aes-xts-plain64, a 512-bit key, 4096-byte sectors, argon2id, with
#      no_read_workqueue and no_write_workqueue stored in the header (kernel 6.10 or later
#      honours them for every later open);
#   2. clevis luks bind: an sss pin over the Tang servers and/or the TPM2, with --threshold of
#      them needed to unlock (default: one). A Tang server alone unlocks only while the host can
#      reach it, so a stolen disk or host is useless away from the network; TPM2 alone ties the
#      disk to the board; both with threshold 2 needs both;
#   3. opens it and makes an XFS filesystem (git's promote rename needs one filesystem under
#      data_dir; fscrypt is ruled out, design §11.8);
#   4. with --mount DIR, adds /etc/crypttab and /etc/fstab entries so it opens and mounts at
#      boot under DIR/<name>, where local-static-provisioner discovers it as a local PV.
#
# The passphrase LUKS is formatted with is printed once and kept nowhere: store it in the
# break-glass vault (it opens the disk when Clevis can't). The device's contents are destroyed.
set -euo pipefail

device="" name="" mount="" threshold=1 tpm2=0 yes=0
tang=()
while [ $# -gt 0 ]; do
	case $1 in
	--device) device=$2 && shift ;;
	--name) name=$2 && shift ;;
	--tang) tang+=("$2") && shift ;;
	--tpm2) tpm2=1 ;;
	--threshold) threshold=$2 && shift ;;
	--mount) mount=$2 && shift ;;
	--yes) yes=1 ;;
	*) echo "unknown flag $1" >&2 && exit 2 ;;
	esac
	shift
done
[ -n "$device" ] && [ -n "$name" ] || { echo "usage: $0 --device DEV --name NAME [--tang URL]... [--tpm2] [--threshold N] [--mount DIR] [--yes]" >&2 && exit 2; }
[ ${#tang[@]} -gt 0 ] || [ "$tpm2" = 1 ] || { echo "need at least one --tang or --tpm2" >&2 && exit 2; }

kernel=$(uname -r | cut -d. -f1-2)
if [ "$(printf '%s\n6.10\n' "$kernel" | sort -V | head -1)" != 6.10 ]; then
	echo "warning: kernel $kernel is older than 6.10; the workqueue flags in the header are ignored" >&2
fi
if [ "$yes" != 1 ]; then
	read -r -p "Destroy everything on $device and encrypt it as $name? [yes/no] " answer
	[ "$answer" = yes ] || exit 1
fi

pass=$(head -c 48 /dev/urandom | base64 | tr -d '\n')
cryptsetup luksFormat --batch-mode --type luks2 \
	--cipher aes-xts-plain64 --key-size 512 --sector-size 4096 --pbkdf argon2id \
	--label "$name" --key-file - "$device" < <(printf %s "$pass")

# sss: {"t": threshold, "pins": {"tang": [{"url": ...}, ...], "tpm2": [{"pcr_ids": "7"}]}}.
pins=""
if [ ${#tang[@]} -gt 0 ]; then
	pins='"tang":['
	for u in "${tang[@]}"; do pins+="{\"url\":\"$u\"},"; done
	pins="${pins%,}]"
fi
if [ "$tpm2" = 1 ]; then
	# PCR 7: Secure Boot state. A firmware or boot-chain change then needs the passphrase.
	pins+="${pins:+,}\"tpm2\":[{\"pcr_bank\":\"sha256\",\"pcr_ids\":\"7\"}]"
fi
clevis luks bind -y -k - -d "$device" sss "{\"t\":$threshold,\"pins\":{$pins}}" < <(printf %s "$pass")

# --persistent stores the workqueue flags in the header; luksFormat alone doesn't.
cryptsetup open --perf-no_read_workqueue --perf-no_write_workqueue --persistent \
	--key-file - "$device" "$name" < <(printf %s "$pass")
mkfs.xfs -q -L "$name" "/dev/mapper/$name"

if [ -n "$mount" ]; then
	uuid=$(cryptsetup luksUUID "$device")
	opts=luks,discard
	[ ${#tang[@]} -eq 0 ] || opts+=",_netdev"
	grep -q "^$name " /etc/crypttab 2>/dev/null || echo "$name UUID=$uuid none $opts" >>/etc/crypttab
	install -d -m 0755 "$mount/$name"
	grep -q " $mount/$name " /etc/fstab || echo "/dev/mapper/$name $mount/$name xfs defaults,noatime,nofail$([ ${#tang[@]} -eq 0 ] || echo ,_netdev) 0 2" >>/etc/fstab
	mount "$mount/$name"
	# Unlock at boot: clevis-luks-askpass answers systemd-cryptsetup from the binding.
	systemctl enable clevis-luks-askpass.path >/dev/null 2>&1 || true
fi

cryptsetup luksDump "$device" | grep -E 'Cipher:|Key:|sector:|Flags|PBKDF|clevis' | sed 's/^/  /'
echo "LUKS passphrase for $name (store it in the break-glass vault, then clear this terminal):"
echo "  $pass"
