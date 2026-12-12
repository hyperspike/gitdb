//go:build failpoints

package failpoint

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Enabled reports whether failpoints are compiled in.
const Enabled = true

type point struct {
	action Action
	hits   int
}

var (
	mu     sync.Mutex
	rules  = map[[2]string]*point{} // {scope, name}
	active atomic.Bool              // fast path: any rule set
	crash  = func(string, string) { os.Exit(137) }
)

// Set enables a rule, replacing any rule for the same scope and name. Action Off removes it.
func Set(r Rule) error {
	if !known(r.Name) {
		return fmt.Errorf("failpoint: unknown name %q", r.Name)
	}
	mu.Lock()
	defer mu.Unlock()
	k := [2]string{r.Scope, r.Name}
	if r.Action.Kind == Off {
		delete(rules, k)
	} else {
		rules[k] = &point{action: r.Action}
	}
	active.Store(len(rules) > 0)
	return nil
}

// Reset removes every rule.
func Reset() {
	mu.Lock()
	defer mu.Unlock()
	clear(rules)
	active.Store(false)
}

// SetCrashHook replaces what Crash does. testcluster uses it to stop one in-process service.
func SetCrashHook(f func(scope, name string)) {
	mu.Lock()
	defer mu.Unlock()
	crash = f
}

// LoadEnv sets the rules in a GITDB_FAILPOINTS spec.
func LoadEnv(spec string) error {
	rs, err := ParseSpec(spec)
	if err != nil {
		return err
	}
	for _, r := range rs {
		if err := Set(r); err != nil {
			return err
		}
	}
	return nil
}

// Inject runs the action set for name, preferring a rule for the context's scope over a global
// one. It returns nil when nothing fires.
func Inject(ctx context.Context, name string) error {
	if !active.Load() {
		return nil
	}
	scope := Scope(ctx)
	mu.Lock()
	p, ok := rules[[2]string{scope, name}]
	if !ok {
		p, ok = rules[[2]string{"", name}]
	}
	if !ok {
		mu.Unlock()
		return nil
	}
	p.hits++
	a, hits, hook := p.action, p.hits, crash
	mu.Unlock()
	if a.Nth > 0 && hits != a.Nth {
		return nil
	}

	switch a.Kind {
	case Error:
		return fmt.Errorf("%w %s: %s", ErrInjected, name, a.Msg)
	case Delay:
		t := time.NewTimer(a.Duration)
		defer t.Stop()
		select {
		case <-t.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	case Hang:
		<-ctx.Done()
		return ctx.Err()
	case Crash:
		hook(scope, name)
		return ErrCrashed
	}
	return nil
}

// Handler serves the failpoints on the admin port, for e2e tests:
//
//	GET    /            list "scope:name=action" lines
//	PUT    /<name>      body is the action; ?scope= limits it to one instance
//	DELETE /<name>      remove (also ?scope=)
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		scope := r.URL.Query().Get("scope")
		switch {
		case r.Method == http.MethodGet && name == "":
			mu.Lock()
			var lines []string
			for k, p := range rules {
				lines = append(lines, fmt.Sprintf("%s:%s=%s hits=%d", k[0], k[1], p.action, p.hits))
			}
			mu.Unlock()
			sort.Strings(lines)
			for _, l := range lines {
				_, _ = fmt.Fprintln(w, l)
			}
		case r.Method == http.MethodPut:
			body, err := io.ReadAll(io.LimitReader(r.Body, 1024))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			a, err := ParseAction(string(body))
			if err == nil {
				err = Set(Rule{Scope: scope, Name: name, Action: a})
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete:
			if err := Set(Rule{Scope: scope, Name: name}); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}
