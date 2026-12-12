//go:build !linux

package node

import "runtime"

// FSType is only meaningful on Linux, where nodes run in production.
func FSType(string) (string, error) { return "unknown (" + runtime.GOOS + ")", nil }
