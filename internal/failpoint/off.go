//go:build !failpoints

package failpoint

import (
	"context"
	"errors"
	"net/http"
)

// Enabled reports whether failpoints are compiled in.
const Enabled = false

// Inject is a no-op without -tags failpoints, and inlines away.
func Inject(context.Context, string) error { return nil }

var errDisabled = errors.New("failpoint: not compiled in (build with -tags failpoints)")

// Set is unavailable without -tags failpoints.
func Set(Rule) error { return errDisabled }

// Reset is a no-op without -tags failpoints.
func Reset() {}

// SetCrashHook is a no-op without -tags failpoints.
func SetCrashHook(func(scope, name string)) {}

// LoadEnv is a no-op without -tags failpoints, but refuses a non-empty spec so a misbuilt
// image fails loudly rather than ignoring GITDB_FAILPOINTS.
func LoadEnv(spec string) error {
	if spec != "" {
		return errDisabled
	}
	return nil
}

// Handler reports that failpoints are not compiled in.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, errDisabled.Error(), http.StatusNotFound)
	})
}
