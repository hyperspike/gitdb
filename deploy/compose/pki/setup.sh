#!/bin/sh
# OpenBao PKI as the cluster CA (M4.X1, compose's `pki` override). Development only: a dev-mode
# server with a root token. It mounts a PKI engine with one role per GitDB role, each allowed
# only its own spiffe://gitdb/<role>/* URI SANs, and an AppRole the agent logs in with.
#
# Production binds each service's login to the one identity it may request: a per-node
# AppRole or Kubernetes auth role, with allowed_uri_sans_template naming that node only. The
# shared AppRole here is a shortcut for one compose host.
set -eu
until bao status >/dev/null 2>&1; do sleep 1; done

if ! bao secrets list | grep -q '^pki/'; then
	bao secrets enable pki
	bao secrets tune -max-lease-ttl=87600h pki
	bao write -field=certificate pki/root/generate/internal common_name="gitdb compose PKI CA" ttl=87600h >/dev/null
	bao write pki/config/urls issuing_certificates="$BAO_ADDR/v1/pki/ca" >/dev/null
fi
# Short certificates, so renewal without a restart happens while you watch (PKI_TTL).
for role in node router reconciler admin; do
	bao write "pki/roles/$role" \
		allowed_uri_sans="spiffe://gitdb/$role/*" \
		allow_any_name=true enforce_hostnames=false allow_ip_sans=true \
		server_flag=true client_flag=true key_type=ec key_bits=256 \
		max_ttl="${PKI_MAX_TTL:-24h}" ttl="${PKI_TTL:-5m}" >/dev/null
done

bao policy write gitdb-pki - >/dev/null <<'HCL'
path "pki/issue/*" { capabilities = ["update"] }
path "pki/cert/ca" { capabilities = ["read"] }
HCL
bao auth list | grep -q '^approle/' || bao auth enable approle
bao write auth/approle/role/gitdb-pki token_policies=gitdb-pki token_ttl=1h token_max_ttl=24h secret_id_ttl=0 >/dev/null

# The agent's credentials and output directories, owned by the services' uid (10001).
install -d -o 10001 -g 10001 -m 700 /pki/.approle
bao read -field=role_id auth/approle/role/gitdb-pki/role-id > /pki/.approle/role_id
bao write -f -field=secret_id auth/approle/role/gitdb-pki/secret-id > /pki/.approle/secret_id
chown 10001:10001 /pki/.approle/role_id /pki/.approle/secret_id
chmod 400 /pki/.approle/role_id /pki/.approle/secret_id
for svc in router reconciler admin node1 node2 node3; do
	install -d -o 10001 -g 10001 -m 700 "/pki/$svc"
done
echo "pki: ready (ttl ${PKI_TTL:-5m})"
