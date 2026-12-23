package router

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/hyperspike/gitdb/internal/transport"
)

// Protection levels (design §11.6).
const (
	LevelStandard   = "standard"
	LevelRestricted = "restricted"
	LevelRegulated  = "regulated"
)

// Bypass push options (design §11.9).
const (
	optBypass         = "gitdb.secret-bypass="          //nolint:gosec // a push option's name, not a credential
	optBypassApproval = "gitdb.secret-bypass-approval=" //nolint:gosec // a push option's name, not a credential
)

// Finding states as secret_findings stores them.
const (
	FindingBlocked  = "blocked"
	FindingBypassed = "bypassed"
	FindingOpen     = "open"
)

var bypassReasons = map[string]bool{"tests": true, "false_positive": true, "fix_later": true}

// Finding is a secret-scan finding as the router records it.
type Finding struct {
	transport.SecretFinding
	State        string
	BypassReason string
	CredentialID int64 // a live GitDB token's credential
}

// SecretOutcome is what the push commits about its secret scan, in the CAS transaction.
type SecretOutcome struct {
	Findings []Finding
	// Skipped is the cap the scan exceeded on a standard repo; the push is accepted, audited,
	// and queued for the reconciler's rescan of Tips minus Exclude.
	Skipped  string // or transport.SkipImport, at any level
	Tips     [][]byte
	Exclude  [][]byte
	Approval string // the bypass approval used, if any (restricted repos)
}

// secretVerdict decides what the scan's findings mean for this repo (design §11.6): block
// (the message for every command, and the findings to record), or proceed with the outcome
// to commit.
func (r *Router) secretVerdict(ctx context.Context, repo Repo, pusher int64, opts []string, hres transport.HookResult, imported bool) (block string, out SecretOutcome, err error) {
	level := repo.ProtectionLevel
	if level == "" {
		level = LevelStandard
	}
	var reason, approval string
	for _, o := range opts {
		if v, ok := strings.CutPrefix(o, optBypass); ok {
			reason = v
		}
		if v, ok := strings.CutPrefix(o, optBypassApproval); ok {
			approval = v
		}
	}
	if hres.ScanSkipped && !imported && level != LevelStandard {
		return fmt.Sprintf("gitdb: secret scan couldn't finish (%s) and this repo is %s; push in smaller parts", hres.SkipReason, level),
			out, nil
	}
	if hres.ScanSkipped {
		out.Skipped = hres.SkipReason
	}

	var blocking, live []string
	for _, f := range hres.Findings {
		rec := Finding{SecretFinding: f, State: FindingOpen}
		switch f.Category {
		case "gitdb_token":
			id, err := r.cfg.Store.LeakedCredential(ctx, f.TokenLookup)
			if err != nil {
				return "", out, err
			}
			if id != 0 {
				rec.CredentialID, rec.State = id, FindingBlocked
				live = append(live, describe(f))
			}
		case "credential":
			rec.State = FindingBlocked
		default: // generic, pii, export_marker
			if level != LevelStandard {
				rec.State = FindingBlocked
			}
		}
		if rec.State == FindingBlocked && rec.CredentialID == 0 {
			blocking = append(blocking, describe(f))
		}
		out.Findings = append(out.Findings, rec)
	}
	if len(live) > 0 {
		return "gitdb: push contains a live GitDB token; revoke it and remove it from history (no bypass): " +
			strings.Join(live, "; "), out, nil
	}
	if len(blocking) == 0 {
		return "", out, nil
	}
	refuse := func(why string) (string, SecretOutcome, error) {
		return fmt.Sprintf("gitdb: secret scan found %s; %s", strings.Join(blocking, "; "), why), out, nil
	}
	switch {
	case reason == "":
		return refuse("remove it from history, or bypass with -o " + optBypass + "<tests|false_positive|fix_later>")
	case !bypassReasons[reason]:
		return refuse("the bypass reason must be tests, false_positive or fix_later")
	case level == LevelRegulated && reason == "fix_later":
		return refuse("fix_later is not allowed on regulated repos")
	case level != LevelStandard && approval == "":
		return refuse(level + " repos need a repo admin's approval: -o " + optBypassApproval + "<id>")
	case level != LevelStandard:
		ok, err := r.cfg.Store.CheckBypassApproval(ctx, repo, pusher, approval)
		if err != nil {
			return "", out, err
		}
		if !ok {
			return refuse("bypass approval " + approval + " is not valid for this repo (used, expired, or your own)")
		}
		out.Approval = approval
	}
	for i := range out.Findings {
		if out.Findings[i].State == FindingBlocked {
			out.Findings[i].State, out.Findings[i].BypassReason = FindingBypassed, reason
		}
	}
	return "", out, nil
}

// describe names a finding for the pusher, without the secret.
func describe(f transport.SecretFinding) string {
	s := f.RuleID + " in " + f.Path
	if f.Line > 0 {
		s += fmt.Sprintf(":%d", f.Line)
	}
	if len(f.CommitOID) > 0 {
		s += " (commit " + hex.EncodeToString(f.CommitOID)[:12] + ")"
	}
	return s
}
