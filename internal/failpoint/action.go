package failpoint

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Kind is what a failpoint does when it fires.
type Kind int

// Failpoint kinds.
const (
	Off   Kind = iota
	Error      // return an error with Arg as its message
	Delay      // sleep for Duration (or until the context ends)
	Hang       // block until the context ends
	Crash      // call the crash hook: os.Exit(137) in a process, stop the service in testcluster
)

// Action is a parsed failpoint action.
type Action struct {
	Kind     Kind
	Msg      string        // Error
	Duration time.Duration // Delay
	// Nth, when positive, fires the action only on the nth hit; other hits pass.
	Nth int
}

// ErrInjected wraps every error a failpoint returns.
var ErrInjected = errors.New("failpoint")

// ErrCrashed is returned by Inject after the crash hook ran and returned (in testcluster), so
// the caller unwinds as if the process had died.
var ErrCrashed = fmt.Errorf("%w: crashed", ErrInjected)

// ParseAction parses "off", "error(msg)", "delay(100ms)", "hang", "crash", optionally prefixed
// by "count(n):" to fire only on the nth hit.
func ParseAction(s string) (Action, error) {
	s = strings.TrimSpace(s)
	var a Action
	if rest, ok := strings.CutPrefix(s, "count("); ok {
		n, tail, ok := strings.Cut(rest, "):")
		v, err := strconv.Atoi(n)
		if !ok || err != nil || v < 1 {
			return a, fmt.Errorf("failpoint: bad count in %q", s)
		}
		a.Nth, s = v, tail
	}
	name, arg, hasArg := strings.Cut(s, "(")
	if hasArg {
		var ok bool
		if arg, ok = strings.CutSuffix(arg, ")"); !ok {
			return a, fmt.Errorf("failpoint: missing ')' in %q", s)
		}
	}
	switch name {
	case "off":
		a.Kind = Off
	case "error":
		a.Kind, a.Msg = Error, arg
	case "delay":
		d, err := time.ParseDuration(arg)
		if err != nil || d < 0 {
			return a, fmt.Errorf("failpoint: bad delay %q", arg)
		}
		a.Kind, a.Duration = Delay, d
	case "hang":
		a.Kind = Hang
	case "crash":
		a.Kind = Crash
	default:
		return a, fmt.Errorf("failpoint: unknown action %q", s)
	}
	if (a.Kind == Off || a.Kind == Hang || a.Kind == Crash) && hasArg {
		return a, fmt.Errorf("failpoint: %s takes no argument", name)
	}
	return a, nil
}

func (a Action) String() string {
	var s string
	switch a.Kind {
	case Off:
		s = "off"
	case Error:
		s = "error(" + a.Msg + ")"
	case Delay:
		s = "delay(" + a.Duration.String() + ")"
	case Hang:
		s = "hang"
	case Crash:
		s = "crash"
	}
	if a.Nth > 0 {
		s = fmt.Sprintf("count(%d):%s", a.Nth, s)
	}
	return s
}

// ParseSpec parses GITDB_FAILPOINTS: "name=action;name=action". Each name may be prefixed by
// "scope:" to apply only to one service instance, e.g. "n1:node/heartbeat=crash".
func ParseSpec(spec string) ([]Rule, error) {
	var rules []Rule
	for part := range strings.SplitSeq(spec, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, act, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("failpoint: %q is not name=action", part)
		}
		var scope string
		if sc, n, ok := strings.Cut(name, ":"); ok && !strings.Contains(sc, "/") {
			scope, name = sc, n
		}
		if !known(name) {
			return nil, fmt.Errorf("failpoint: unknown name %q", name)
		}
		a, err := ParseAction(act)
		if err != nil {
			return nil, err
		}
		rules = append(rules, Rule{Scope: scope, Name: name, Action: a})
	}
	return rules, nil
}

// Rule enables an action on a failpoint, for one scope or (when Scope is empty) all.
type Rule struct {
	Scope  string
	Name   string
	Action Action
}

func known(name string) bool {
	for _, n := range Names {
		if n == name {
			return true
		}
	}
	return false
}
