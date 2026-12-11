// Command gitdblint runs GitDB's project-specific analyzers, which golangci-lint can't express.
package main

import (
	"golang.org/x/tools/go/analysis/multichecker"

	"github.com/hyperspike/gitdb/tools/gitdblint/dataprotect"
)

func main() {
	multichecker.Main(dataprotect.Analyzer)
}
