#!/bin/sh
# Runs once, on the member that initialises the cluster: create the gitdb database.
set -eu
psql -v ON_ERROR_STOP=1 -q "$1" -c 'CREATE DATABASE gitdb'
