package scan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect"
	"github.com/zricethezav/gitleaks/v8/logging"

	"github.com/hyperspike/gitdb/internal/auth"
)

// gitdbRules are GitDB's rules beside Gitleaks' defaults, in the Gitleaks rule format. Each
// carries its category as a "gitdb:<category>" tag. PII rules are anchored on context words:
// bare digit patterns are too noisy in code (research note §4).
const gitdbRules = `
[[rules]]
id = "us-ssn"
description = "US Social Security number next to a label"
regex = '''(?i)\b(?:ssn|social[ _-]?security(?:[ _-]?(?:no|num|number))?)\b[\s"':=#-]{1,6}([0-8]\d{2}-\d{2}-\d{4})\b'''
secretGroup = 1
keywords = ["ssn", "social"]
tags = ["gitdb:pii"]

[[rules]]
id = "payment-card-number"
description = "Payment card number next to a label (Luhn-checked)"
regex = '''(?i)\b(?:card[ _-]?(?:no|num|number)|cc[ _-]?num(?:ber)?|pan)\b[\s"':=#-]{1,6}((?:\d[ -]?){12,18}\d)\b'''
secretGroup = 1
keywords = ["card", "ccnum", "cc_num", "cc-num", "pan"]
tags = ["gitdb:pii"]

[[rules]]
id = "export-itar"
description = "ITAR marking"
regex = '''\b(?:ITAR[ -](?:controlled|restricted)|International Traffic in Arms Regulations)\b'''
keywords = ["itar", "international traffic in arms"]
tags = ["gitdb:export_marker"]

[[rules]]
id = "export-ear"
description = "EAR export classification marking"
regex = '''\b(?:EAR99|ECCN:?\s*[0-9][A-E][0-9]{3}[a-z0-9.]*)\b'''
keywords = ["ear99", "eccn"]
tags = ["gitdb:export_marker"]

[[rules]]
id = "export-controlled-banner"
description = "Export-controlled banner"
regex = '''(?i)\bexport[ -]controlled\b'''
keywords = ["export controlled", "export-controlled"]
tags = ["gitdb:export_marker"]

[[rules]]
id = "cui-marking"
description = "Controlled Unclassified Information marking"
regex = '''\bCUI//[A-Z]{2,}'''
keywords = ["cui//"]
tags = ["gitdb:export_marker"]
`

// genericRules are Gitleaks rules matched on shape and entropy rather than a provider's
// format; they alert on standard repos instead of blocking.
var genericRules = map[string]bool{"generic-api-key": true}

// gitdbToken finds candidate GitDB tokens; auth.ParseToken's CRC check confirms them.
var gitdbToken = regexp.MustCompile(`gdb_(?:pat|svc|ses)_[0-9A-Za-z]{49}`)

var (
	quietOnce sync.Once

	defaultOnce   sync.Once
	defaultEngine *Gitleaks
	defaultErr    error
)

// Default is the process's shared Gitleaks engine, built on first use.
func Default() (*Gitleaks, error) {
	defaultOnce.Do(func() { defaultEngine, defaultErr = NewGitleaks() })
	return defaultEngine, defaultErr
}

// Gitleaks is the Engine over Gitleaks' detector (MIT) with its default rules and GitDB's.
type Gitleaks struct {
	d        *detect.Detector
	category map[string]Category
	version  string
}

// NewGitleaks builds the engine. It's slow (it compiles a few hundred regexps); build it once.
func NewGitleaks() (*Gitleaks, error) {
	quietOnce.Do(func() { logging.Logger = zerolog.Nop() })
	cfg, err := loadConfig(config.DefaultConfig)
	if err != nil {
		return nil, fmt.Errorf("scan: gitleaks rules: %w", err)
	}
	extra, err := loadConfig(gitdbRules)
	if err != nil {
		return nil, fmt.Errorf("scan: gitdb rules: %w", err)
	}
	cat := map[string]Category{}
	for id := range cfg.Rules {
		cat[id] = Credential
		if genericRules[id] {
			cat[id] = Generic
		}
	}
	for id, r := range extra.Rules {
		if _, dup := cfg.Rules[id]; dup {
			return nil, fmt.Errorf("scan: rule %s is defined twice", id)
		}
		cfg.Rules[id] = r
		cfg.OrderedRules = append(cfg.OrderedRules, id)
		for _, k := range r.Keywords {
			cfg.Keywords[strings.ToLower(k)] = struct{}{}
		}
		cat[id] = Credential
		for _, t := range r.Tags {
			if c, ok := strings.CutPrefix(t, "gitdb:"); ok {
				cat[id] = Category(c)
			}
		}
	}
	h := sha256.Sum256([]byte(config.DefaultConfig + "\x00" + gitdbRules + "\x00" + gitdbToken.String()))
	d := detect.NewDetector(cfg)
	d.MaxDecodeDepth = 2 // look inside base64/hex/percent-encoded values, as gitleaks does by default
	return &Gitleaks{d: d, category: cat, version: hex.EncodeToString(h[:8])}, nil
}

func loadConfig(toml string) (config.Config, error) {
	v := viper.New()
	v.SetConfigType("toml")
	if err := v.ReadConfig(strings.NewReader(toml)); err != nil {
		return config.Config{}, err
	}
	var vc config.ViperConfig
	if err := v.Unmarshal(&vc); err != nil {
		return config.Config{}, err
	}
	return vc.Translate()
}

// Version implements Engine.
func (g *Gitleaks) Version() string { return g.version }

// Scan implements Engine.
func (g *Gitleaks) Scan(ctx context.Context, content []byte) []Match {
	var out []Match
	s := string(content)
	for _, loc := range gitdbToken.FindAllStringIndex(s, -1) {
		tok := s[loc[0]:loc[1]]
		if _, err := auth.ParseToken(tok); err == nil {
			out = append(out, Match{RuleID: "gitdb-token", Category: GitDBToken, Secret: tok, Line: strings.Count(s[:loc[0]], "\n") + 1})
		}
	}
	for _, f := range g.d.DetectContext(ctx, detect.Fragment{Raw: s}) { //nolint:staticcheck // DetectContext takes detect.Fragment until gitleaks v9
		if f.RuleID == "payment-card-number" && !luhn(f.Secret) {
			continue
		}
		out = append(out, Match{RuleID: f.RuleID, Category: g.category[f.RuleID], Secret: f.Secret, Line: f.StartLine + 1})
	}
	return out
}

func luhn(s string) bool {
	sum, n := 0, 0
	for i := len(s) - 1; i >= 0; i-- {
		c := s[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if n%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		n++
	}
	return n >= 13 && sum%10 == 0
}
