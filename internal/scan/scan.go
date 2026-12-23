// Package scan is GitDB's secret scanner (design §11.9): new blobs only, each once, through a
// swappable rule engine, within caps and a time budget. It reports rule ids, locations and an
// HMAC fingerprint of each secret, never the secret.
package scan

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"io"
	"time"
)

// Category groups rules so each protection level can block or alert per category (§11.6).
type Category string

// Categories.
const (
	// Credential: high-confidence credential rules. Block on every level.
	Credential Category = "credential"
	// Generic: entropy-based catch-all credential rules, which are noisy. Alert on standard,
	// block on restricted.
	Generic Category = "generic"
	// PII: personal data patterns. Alert on standard, block on restricted.
	PII Category = "pii"
	// ExportMarker: export-control banners and markings. Alert on standard, block on restricted.
	ExportMarker Category = "export_marker"
	// GitDBToken: one of GitDB's own tokens, CRC-checked. The router blocks a live one with no
	// bypass.
	GitDBToken Category = "gitdb_token"
)

// Match is one hit in one blob. Secret stays inside the node process.
type Match struct {
	RuleID   string
	Category Category
	Secret   string
	Line     int
}

// Engine is a rule engine. Implementations are safe for concurrent use. Matches come in
// order of precedence: when two rules match one secret, the scanner keeps the first.
type Engine interface {
	Scan(ctx context.Context, content []byte) []Match
	// Version identifies the rule set; the reconciler re-baselines repos when it changes.
	Version() string
}

// Limits are the caps of design §11.9. Zero means no limit.
type Limits struct {
	MaxBlob  int64         // larger blobs aren't scanned (secret_scan_max_blob)
	MaxPaths int           // more new blobs than this skips the scan (secret_scan_max_paths)
	MaxLines int           // more lines in total skips the scan (secret_scan_max_lines)
	Budget   time.Duration // a longer scan is skipped (secret_scan_budget)
	// Attribute bounds finding the commits hits came in with; 0 is 30s. Hits it doesn't get to
	// keep no commit.
	Attribute time.Duration
}

// Skip reasons.
const (
	SkipPaths  = "max_paths"
	SkipLines  = "max_lines"
	SkipBudget = "budget"
)

// Blob is a new blob to scan.
type Blob struct {
	OID, Path string
	Size      int64
}

// Source is where a scan reads from: the push's quarantine, or a repo for the rescan.
type Source interface {
	// Blobs lists the new blobs, each once.
	Blobs(ctx context.Context) ([]Blob, error)
	// Read returns a blob's content.
	Read(ctx context.Context, oid string) (io.Reader, error)
	// Commit returns the commit that introduced oid, for attributing a hit; "" if unknown.
	Commit(ctx context.Context, oid string) (string, error)
}

// Finding is a hit as it leaves the node.
type Finding struct {
	RuleID      string
	Category    Category
	BlobOID     string
	Path        string
	CommitOID   string
	Line        int
	Fingerprint []byte // HMAC-SHA256(key, secret)
	// TokenLookup is sha256(token) for a GitDBToken hit, so the router can tell a live
	// token from a dead one; it's the credentials lookup key, not the token.
	TokenLookup []byte
}

// Result is a scan's outcome. Findings found before a skip are kept.
type Result struct {
	Findings []Finding
	Skipped  string // "" or a Skip reason
	Scanned  int    // blobs scanned
	Oversize int    // blobs over MaxBlob, not scanned
	Binary   int    // blobs that look binary, not scanned
	Lines    int
}

// Scanner runs an Engine over a Source within Limits.
type Scanner struct {
	Engine Engine
	Limits Limits
	// Key is the HMAC key for fingerprints, a Restricted platform key (§11.9).
	Key []byte
}

// Scan scans src's new blobs.
func (s *Scanner) Scan(parent context.Context, src Source) (Result, error) {
	var res Result
	ctx := parent
	if s.Limits.Budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(parent, s.Limits.Budget, errBudget)
		defer cancel()
	}
	// over reports whether the budget (not the caller) ended the scan, and marks it skipped.
	over := func() bool {
		if parent.Err() == nil && errors.Is(context.Cause(ctx), errBudget) {
			res.Skipped = SkipBudget
			return true
		}
		return false
	}
	blobs, err := src.Blobs(ctx)
	if err != nil {
		if over() {
			return res, nil
		}
		return res, err
	}
	if s.Limits.MaxPaths > 0 && len(blobs) > s.Limits.MaxPaths {
		res.Skipped = SkipPaths
		return res, nil
	}
	seen := map[string]bool{}
	for _, b := range blobs {
		if seen[b.OID] {
			continue
		}
		seen[b.OID] = true
		if s.Limits.MaxBlob > 0 && b.Size > s.Limits.MaxBlob {
			res.Oversize++
			continue
		}
		if ctx.Err() != nil {
			if over() {
				break
			}
			return res, parent.Err()
		}
		r, err := src.Read(ctx, b.OID)
		if err != nil {
			if over() {
				break
			}
			return res, err
		}
		body, err := io.ReadAll(r)
		if err != nil {
			return res, err
		}
		if binary(body) {
			res.Binary++
			continue
		}
		res.Lines += bytes.Count(body, []byte{'\n'}) + 1
		if s.Limits.MaxLines > 0 && res.Lines > s.Limits.MaxLines {
			res.Skipped = SkipLines
			return res, nil
		}
		res.Scanned++
		matches := s.Engine.Scan(ctx, body)
		if ctx.Err() != nil && !over() {
			return res, parent.Err()
		}
		// One secret in one blob is one finding, under the first rule that matched it (the
		// engine reports GitDB tokens first).
		secrets := map[string]bool{}
		for _, m := range matches {
			if secrets[m.Secret] {
				continue
			}
			secrets[m.Secret] = true
			f := Finding{RuleID: m.RuleID, Category: m.Category, BlobOID: b.OID, Path: b.Path, Line: m.Line,
				Fingerprint: s.fingerprint(m.Secret)}
			if m.Category == GitDBToken {
				h := sha256.Sum256([]byte(m.Secret))
				f.TokenLookup = h[:]
			}
			res.Findings = append(res.Findings, f)
		}
		if res.Skipped != "" {
			break
		}
	}
	// Attribution only for hits, on a fresh deadline: a scan over budget still names its hits.
	actx, cancel := context.WithTimeout(context.WithoutCancel(parent), cmp.Or(s.Limits.Attribute, 30*time.Second))
	defer cancel()
	commits := map[string]string{}
	for i := range res.Findings {
		f := &res.Findings[i]
		c, ok := commits[f.BlobOID]
		if !ok {
			if c, err = src.Commit(actx, f.BlobOID); err != nil {
				if actx.Err() != nil && parent.Err() == nil {
					break
				}
				return res, err
			}
			commits[f.BlobOID] = c
		}
		f.CommitOID = c
	}
	return res, nil
}

var errBudget = errors.New("scan: secret_scan_budget exceeded")

func (s *Scanner) fingerprint(secret string) []byte {
	m := hmac.New(sha256.New, s.Key)
	m.Write([]byte(secret))
	return m.Sum(nil)
}

// binary is git's heuristic: a NUL in the first 8000 bytes.
func binary(b []byte) bool {
	return bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0
}
