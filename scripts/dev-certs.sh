#!/usr/bin/env bash
# Generate a development CA and mTLS certificates for the compose cluster (plan M0.6).
# M4 automates issuance; these are for local development only.
#
#   scripts/dev-certs.sh [out-dir]     (default: deploy/compose/certs)
#
# Each certificate is valid for both server and client auth, with the compose service name and
# localhost as SANs. GitDB services also get their identity as a URI SAN,
# spiffe://gitdb/<role>/<name> (M4.X1); a GitDB certificate from before that is reissued.
# Other existing files are kept, so re-running is safe.
set -euo pipefail
out=${1:-deploy/compose/certs}
mkdir -p "$out"
cd "$out"
umask 077

if [ ! -f ca.pem ]; then
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 3650 \
		-subj "/CN=gitdb dev CA" -keyout ca-key.pem -out ca.pem 2>/dev/null
fi

# issue <file> <CN> <URI SAN or ""> <DNS SANs...>
issue() {
	local name=$1 cn=$2 uri=$3
	shift 3
	if [ -f "$name.pem" ]; then
		if [ -z "$uri" ] || openssl x509 -in "$name.pem" -noout -text 2>/dev/null | grep -qF "URI:$uri"; then
			return
		fi
	fi
	local san=""
	[ -n "$uri" ] && san+="URI:$uri,"
	for d in "$@" localhost; do san+="DNS:$d,"; done
	openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
		-subj "/CN=$cn" -keyout "$name-key.pem" -out "$name.csr" 2>/dev/null
	openssl x509 -req -in "$name.csr" -CA ca.pem -CAkey ca-key.pem -CAcreateserial -days 825 \
		-extfile <(printf 'subjectAltName=%sIP:127.0.0.1\nextendedKeyUsage=serverAuth,clientAuth\nkeyUsage=digitalSignature\n' "$san") \
		-out "$name.pem" 2>/dev/null
	rm -f "$name.csr"
}

issue router router spiffe://gitdb/router/router1 router
issue reconciler reconciler spiffe://gitdb/reconciler/reconciler1 reconciler
issue admin admin spiffe://gitdb/admin/admin admin
for n in node1 node2 node3 node4 node5; do
	issue "$n" "$n" "spiffe://gitdb/node/$n" "$n"
done
# PostgreSQL (M2.L4): the members' server certificate, reached directly or through toxiproxy,
# and each node's client certificate, whose CN is its login role (pg_hba "cert").
issue postgres postgres "" pg1 pg2 toxiproxy
for n in node1 node2 node3 node4 node5; do
	issue "pg-node_$n" "node_$n" ""
done
# The platform KEK that wraps router_keys (design §11.8, M2.C5). A key file is for development
# only; production uses Transit or KMS.
if [ ! -f platform.kek ]; then
	printf 'v1 %s\n' "$(openssl rand -base64 32)" > platform.kek
fi
# The s3 service's root secret (compose's ROOT_SECRET_KEY), for the object_store settings.
printf 'gitdb-dev-secret\n' > s3-secret
printf 'gitdb-node-dev-secret\n' > s3-node-secret
# The libsodium key WAL-G encrypts PostgreSQL backups with (M4.B3). Development only.
[ -f pg-backup.key ] || openssl rand -hex 32 > pg-backup.key
# The router's and reconciler's PostgreSQL passwords, as a libpq passfile their DSNs name
# (passfile=), so no password sits in the DSN (M4.X1).
printf '*:*:*:gitdb_router:dev\n*:*:*:gitdb_reconciler:dev\n' > pgpass
# SSH host keys shared by every router (design §10.3, M3.S1).
for t in ed25519 ecdsa; do
	[ -f "ssh_host_${t}_key" ] || ssh-keygen -q -t "$t" -N '' -C gitdb-dev -f "ssh_host_${t}_key"
done
echo "dev certificates in $out"
