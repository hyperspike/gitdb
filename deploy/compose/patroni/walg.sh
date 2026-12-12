#!/bin/sh
# wal-g with the compose settings (M4.B3): the s3 service's bucket under pg/, encrypted with
# libsodium under the key in /certs/pg-backup.key. Development only: production takes the
# same settings from its secret store, with credentials limited to pg/.
set -eu
export WALG_S3_PREFIX="${WALG_S3_PREFIX:-s3://gitdb-backups/pg}"
export AWS_ENDPOINT="${AWS_ENDPOINT:-http://s3:7070}"
export AWS_REGION="${AWS_REGION:-us-east-1}"
export AWS_S3_FORCE_PATH_STYLE=true
export AWS_ACCESS_KEY_ID="${AWS_ACCESS_KEY_ID:-gitdbadmin}"
AWS_SECRET_ACCESS_KEY="$(cat /certs/s3-secret)"
export AWS_SECRET_ACCESS_KEY
export WALG_LIBSODIUM_KEY_PATH=/certs/pg-backup.key
export WALG_LIBSODIUM_KEY_TRANSFORM=hex
export PGHOST=/var/run/postgresql PGUSER=postgres
exec wal-g "$@"
