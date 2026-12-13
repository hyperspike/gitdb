#!/bin/sh
# The compose stand-in for a secret store's mount (M4.X1). GitDB services refuse key files
# that other users can read, but a bind mount from a macOS or Windows host can't give the
# services' uid (10001) a private file. This copies the dev certificates and keys from /src
# into the "secrets" volume: certificates and CA bundles 0444, keys and credentials 0400 owned
# by 10001. The CA's own key is not copied: no service needs it.
#
# Re-running it rotates in place (`docker compose run --rm secrets` after scripts/dev-certs.sh
# reissued something): each file is replaced by a rename, and the services reload their TLS
# files without a restart.
set -eu
src=/src dst=/certs
for f in "$src"/*; do
	name=$(basename "$f")
	case "$name" in
	ca-key.pem | ca.srl | *.csr) continue ;;
	*-key.pem | *_key | s3-secret | s3-node-secret | platform.kek | pg-backup.key | pgpass) mode=0400 ;;
	*) mode=0444 ;;
	esac
	cp "$f" "$dst/.$name.tmp"
	chown 10001:10001 "$dst/.$name.tmp"
	chmod "$mode" "$dst/.$name.tmp"
	mv "$dst/.$name.tmp" "$dst/$name"
done
echo "secrets: $(ls "$dst" | wc -l) files in $dst"
