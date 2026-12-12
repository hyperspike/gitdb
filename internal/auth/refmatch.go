package auth

import (
	"fmt"
	"path"
	"strings"
)

// MatchRef reports whether ref matches a ref-rule or credential-scope pattern (design §11.3).
// Patterns are '/'-separated: in a segment '*', '?' and '[...]' work as in path.Match and never
// cross a '/', and a whole segment "**" matches any number of segments, including none. So
// "refs/tags/v*" matches refs/tags/v1.2 but not refs/tags/v1/x, and "refs/heads/**" matches
// every branch. A malformed pattern matches nothing; CheckRefPattern refuses it up front.
func MatchRef(pattern, ref string) bool {
	return matchSegs(strings.Split(pattern, "/"), strings.Split(ref, "/"))
}

func matchSegs(pat, ref []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for i := 0; i <= len(ref); i++ {
				if matchSegs(pat[1:], ref[i:]) {
					return true
				}
			}
			return false
		}
		if len(ref) == 0 {
			return false
		}
		if ok, err := path.Match(pat[0], ref[0]); !ok || err != nil {
			return false
		}
		pat, ref = pat[1:], ref[1:]
	}
	return len(ref) == 0
}

// MatchAnyRef reports whether ref matches one of patterns.
func MatchAnyRef(patterns []string, ref string) bool {
	for _, p := range patterns {
		if MatchRef(p, ref) {
			return true
		}
	}
	return false
}

// CheckRefPattern validates a pattern: it starts with "refs/", has no empty segment, and every
// segment is a valid path.Match pattern.
func CheckRefPattern(p string) error {
	if !strings.HasPrefix(p, "refs/") || len(p) > 255 {
		return fmt.Errorf("ref pattern %q must start with refs/ and be at most 255 bytes", p)
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" {
			return fmt.Errorf("ref pattern %q has an empty segment", p)
		}
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("ref pattern %q: %w", p, err)
		}
	}
	return nil
}
