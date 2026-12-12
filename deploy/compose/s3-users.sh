#!/bin/sh
# Creates the nodes' S3 user on the compose versitygw, once (M4.B4, design §9.1). The bucket
# policy that makes it write-only is s3-init's `gitdb-admin bucket init`.
set -eu
admin() { versitygw admin -a gitdbadmin -s gitdb-dev-secret --er http://s3:7071 "$@"; }
until admin list-users >/dev/null 2>&1; do sleep 1; done
if admin list-users | grep -q '^gitdb-node '; then
  exit 0
fi
admin create-user --access gitdb-node --secret "$(cat /certs/s3-node-secret)" --role user
