// Command git-credential-gitdb is a git credential helper for sessions started with `gitdb login` (design §11.2).
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "git-credential-gitdb: not implemented yet")
	os.Exit(1)
}
