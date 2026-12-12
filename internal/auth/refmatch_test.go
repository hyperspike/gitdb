package auth

import "testing"

func TestMatchRef(t *testing.T) {
	for _, tc := range []struct {
		pattern, ref string
		want         bool
	}{
		{"refs/heads/main", "refs/heads/main", true},
		{"refs/heads/main", "refs/heads/main2", false},
		{"refs/tags/v*", "refs/tags/v1.2", true},
		{"refs/tags/v*", "refs/tags/v1/x", false},
		{"refs/tags/v*", "refs/tags/x1", false},
		{"refs/heads/release/*", "refs/heads/release/1.0", true},
		{"refs/heads/release/*", "refs/heads/release", false},
		{"refs/heads/**", "refs/heads/a/b/c", true},
		{"refs/heads/**", "refs/heads", true},
		{"refs/**/main", "refs/heads/main", true},
		{"refs/**/main", "refs/main", true},
		{"refs/**/main", "refs/heads/x/main2", false},
		{"refs/heads/[ab]", "refs/heads/a", true},
		{"refs/heads/[", "refs/heads/[", false}, // malformed matches nothing
	} {
		if got := MatchRef(tc.pattern, tc.ref); got != tc.want {
			t.Errorf("MatchRef(%q, %q) = %v, want %v", tc.pattern, tc.ref, got, tc.want)
		}
	}
}

func TestCheckRefPattern(t *testing.T) {
	for _, ok := range []string{"refs/heads/main", "refs/tags/v*", "refs/heads/**", "refs/heads/[a-z]*"} {
		if err := CheckRefPattern(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "heads/main", "refs//x", "refs/heads/", "refs/heads/[", "refs/" + string(make([]byte, 300))} {
		if err := CheckRefPattern(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
