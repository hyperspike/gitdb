#!/usr/bin/env bash
# Generate a development CA and mTLS certificates for the compose cluster (plan M0.6).
# M4 automates issuance; these are for local development only.
#
#   scripts/dev-certs.sh [out-dir]     (default: deploy/compose/certs)
#
# Each certificate is valid for both server and client auth, with the compose service name and
# localhost as SANs. Existing files are kept, so re-running is safe.
set -euo pipefail
out=${1:-deploy/compose/certs}
mkdir -p "$out"
cd "$out"
umask 077

if [ ! -f ca.pem ]; then
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 3650 \
		-subj "/CN=gitdb dev CA" -keyout ca-key.pem -out ca.pem 2>/dev/null
fi

for svc in router reconciler node1 node2 node3 admin; do
	[ -f "$svc.pem" ] && continue
	openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
		-subj "/CN=$svc" -keyout "$svc-key.pem" -out "$svc.csr" 2>/dev/null
	openssl x509 -req -in "$svc.csr" -CA ca.pem -CAkey ca-key.pem -CAcreateserial -days 825 \
		-extfile <(printf 'subjectAltName=DNS:%s,DNS:localhost,IP:127.0.0.1\nextendedKeyUsage=serverAuth,clientAuth\nkeyUsage=digitalSignature\n' "$svc") \
		-out "$svc.pem" 2>/dev/null
	rm -f "$svc.csr"
done
echo "dev certificates in $out"
