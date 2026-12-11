package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Duration is a time.Duration that also accepts the day and year suffixes design §13 uses
// ("14d", "1y" = 365d), and prints them back the same way.
type Duration time.Duration

const (
	day  = 24 * time.Hour
	year = 365 * day
)

// D returns d as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// ParseDuration parses a Go duration, or an integer count of days ("14d") or years ("1y").
func ParseDuration(s string) (Duration, error) {
	s = strings.TrimSpace(s)
	for suffix, unit := range map[string]time.Duration{"d": day, "y": year} {
		if n, ok := strings.CutSuffix(s, suffix); ok {
			v, err := strconv.ParseInt(n, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("invalid duration %q", s)
			}
			return Duration(time.Duration(v) * unit), nil
		}
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	return Duration(v), nil
}

func (d Duration) String() string {
	v := time.Duration(d)
	switch {
	case v != 0 && v%year == 0:
		return fmt.Sprintf("%dy", v/year)
	case v != 0 && v%day == 0:
		return fmt.Sprintf("%dd", v/day)
	}
	return v.String()
}

// Size is a byte count that accepts the binary units design §13 uses ("8 MiB", "1 GiB").
type Size int64

var sizeUnits = []struct {
	suffix string
	mult   int64
}{
	{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"B", 1},
}

// ParseSize parses a byte count with an optional binary unit.
func ParseSize(s string) (Size, error) {
	s = strings.TrimSpace(s)
	mult := int64(1)
	for _, u := range sizeUnits {
		if n, ok := strings.CutSuffix(s, u.suffix); ok {
			s, mult = strings.TrimSpace(n), u.mult
			break
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return Size(v * mult), nil
}

func (s Size) String() string {
	for _, u := range sizeUnits {
		if s != 0 && int64(s)%u.mult == 0 {
			if u.suffix == "B" {
				return strconv.FormatInt(int64(s), 10)
			}
			return fmt.Sprintf("%d %s", int64(s)/u.mult, u.suffix)
		}
	}
	return strconv.FormatInt(int64(s), 10)
}
