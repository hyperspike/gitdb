#!/usr/bin/env bash
# CI entry point (plan M0.1): generated code must be up to date, then lint and test.
set -euo pipefail
cd "$(dirname "$0")/.."

make generate
if [ -n "$(git status --porcelain)" ]; then
	echo "ci: 'make generate' changed files; commit the regenerated code:" >&2
	git status --porcelain >&2
	git --no-pager diff >&2
	exit 1
fi

make lint
make test
make test-integration
