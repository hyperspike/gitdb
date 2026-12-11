// Command gitdb-router is the front-end service: it terminates git over SSH and HTTPS, tees pushes to replicas and commits refs (design §2).
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "gitdb-router: not implemented yet")
	os.Exit(1)
}
