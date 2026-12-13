# OpenBao Agent issuing every GitDB service's mTLS certificate (M4.X1, compose's `pki`
# override). pkiCert issues a certificate and issues a new one as the old nears expiry; the
# services notice the rewritten files and reload them without a restart.
#
# Each service gets /pki/<service>/tls.pem (certificate, then key: tls.cert_file and
# tls.key_file may name the same file) and /pki/<service>/ca.pem (tls.ca_file).
pid_file = "/tmp/agent.pid"

vault {
  address = "http://openbao:8200"
}

auto_auth {
  method "approle" {
    config = {
      role_id_file_path                   = "/pki/.approle/role_id"
      secret_id_file_path                 = "/pki/.approle/secret_id"
      remove_secret_id_file_after_reading = false
    }
  }
}

template_config {
  exit_on_retry_failure = true
}

template {
  contents    = "{{ with pkiCert \"pki/issue/router\" \"common_name=router\" \"alt_names=router,localhost\" \"ip_sans=127.0.0.1\" \"uri_sans=spiffe://gitdb/router/router1\" }}{{ .Cert }}{{ .Key }}{{ end }}"
  destination = "/pki/router/tls.pem"
  perms       = "0400"
}

template {
  contents    = "{{ with secret \"pki/cert/ca\" }}{{ .Data.certificate }}{{ end }}"
  destination = "/pki/router/ca.pem"
  perms       = "0444"
}

template {
  contents    = "{{ with pkiCert \"pki/issue/reconciler\" \"common_name=reconciler\" \"alt_names=reconciler,localhost\" \"ip_sans=127.0.0.1\" \"uri_sans=spiffe://gitdb/reconciler/reconciler1\" }}{{ .Cert }}{{ .Key }}{{ end }}"
  destination = "/pki/reconciler/tls.pem"
  perms       = "0400"
}

template {
  contents    = "{{ with secret \"pki/cert/ca\" }}{{ .Data.certificate }}{{ end }}"
  destination = "/pki/reconciler/ca.pem"
  perms       = "0444"
}

template {
  contents    = "{{ with pkiCert \"pki/issue/admin\" \"common_name=admin\" \"alt_names=admin,localhost\" \"ip_sans=127.0.0.1\" \"uri_sans=spiffe://gitdb/admin/admin\" }}{{ .Cert }}{{ .Key }}{{ end }}"
  destination = "/pki/admin/tls.pem"
  perms       = "0400"
}

template {
  contents    = "{{ with secret \"pki/cert/ca\" }}{{ .Data.certificate }}{{ end }}"
  destination = "/pki/admin/ca.pem"
  perms       = "0444"
}

template {
  contents    = "{{ with pkiCert \"pki/issue/node\" \"common_name=node1\" \"alt_names=node1,localhost\" \"ip_sans=127.0.0.1\" \"uri_sans=spiffe://gitdb/node/node1\" }}{{ .Cert }}{{ .Key }}{{ end }}"
  destination = "/pki/node1/tls.pem"
  perms       = "0400"
}

template {
  contents    = "{{ with secret \"pki/cert/ca\" }}{{ .Data.certificate }}{{ end }}"
  destination = "/pki/node1/ca.pem"
  perms       = "0444"
}

template {
  contents    = "{{ with pkiCert \"pki/issue/node\" \"common_name=node2\" \"alt_names=node2,localhost\" \"ip_sans=127.0.0.1\" \"uri_sans=spiffe://gitdb/node/node2\" }}{{ .Cert }}{{ .Key }}{{ end }}"
  destination = "/pki/node2/tls.pem"
  perms       = "0400"
}

template {
  contents    = "{{ with secret \"pki/cert/ca\" }}{{ .Data.certificate }}{{ end }}"
  destination = "/pki/node2/ca.pem"
  perms       = "0444"
}

template {
  contents    = "{{ with pkiCert \"pki/issue/node\" \"common_name=node3\" \"alt_names=node3,localhost\" \"ip_sans=127.0.0.1\" \"uri_sans=spiffe://gitdb/node/node3\" }}{{ .Cert }}{{ .Key }}{{ end }}"
  destination = "/pki/node3/tls.pem"
  perms       = "0400"
}

template {
  contents    = "{{ with secret \"pki/cert/ca\" }}{{ .Data.certificate }}{{ end }}"
  destination = "/pki/node3/ca.pem"
  perms       = "0444"
}
