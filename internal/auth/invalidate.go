package auth

import (
	"encoding/json"
	"strings"
)

// AuthzEvent is one change to an identity or access table, from NOTIFY gitdb_authz (design
// §11.4). Zero ids are absent.
type AuthzEvent struct {
	Table      string `json:"t"`
	Principal  int64  `json:"p,omitempty"`
	Credential int64  `json:"c,omitempty"`
	Team       int64  `json:"tm,omitempty"`
	Repo       int64  `json:"r,omitempty"`
}

// ParseAuthzEvent decodes a gitdb_authz payload. A payload it can't read is returned as an
// event for no known table, which invalidates everything.
func ParseAuthzEvent(payload string) AuthzEvent {
	var ev AuthzEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return AuthzEvent{}
	}
	return ev
}

// Invalidate drops the cached credentials an event may have changed. Anything it can't narrow
// down flushes the whole cache: these tables change rarely, and a flush only costs lookups.
func (a *Authenticator) Invalidate(ev AuthzEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case ev.Table == "credentials" && ev.Credential != 0:
		for k, e := range a.cache {
			if e.p != nil && e.p.CredentialID == ev.Credential {
				delete(a.cache, k)
			}
		}
	case ev.Table == "principals" && ev.Principal != 0:
		for k, e := range a.cache {
			if e.p != nil && e.p.ID == ev.Principal {
				delete(a.cache, k)
			}
		}
	case ev.Table == "grants", ev.Table == "team_members", ev.Table == "repos":
		// Roles, not identities: the Authorizer's business.
	case ev.Table == "org_members" && ev.Principal != 0:
		// An org CA certifies only members: drop the user's certificate logins.
		for k, e := range a.cache {
			if strings.HasPrefix(k, "ssh_cert:") && (e.p == nil || e.p.ID == ev.Principal) {
				delete(a.cache, k)
			}
		}
	default:
		clear(a.cache)
		clear(a.cas)
		clear(a.issuers)
		clear(a.policies)
	}
}

// Flush drops every cached credential, for when notifications may have been missed (F31).
func (a *Authenticator) Flush() {
	a.mu.Lock()
	clear(a.cache)
	clear(a.cas)
	clear(a.issuers)
	clear(a.policies)
	a.mu.Unlock()
}

// Invalidate drops the cached roles an event may have changed.
func (z *Authorizer) Invalidate(ev AuthzEvent) {
	z.mu.Lock()
	defer z.mu.Unlock()
	drop := func(match func(k [3]int64) bool) {
		for k := range z.cache {
			if match(k) {
				delete(z.cache, k)
			}
		}
	}
	switch {
	case ev.Table == "org_members", ev.Table == "ssh_revocations", ev.Table == "trusted_issuers":
		// Identity only: no role changes.
	case ev.Principal != 0 && (ev.Table == "principals" || ev.Table == "grants" || ev.Table == "team_members"):
		drop(func(k [3]int64) bool { return k[0] == ev.Principal })
	case ev.Table == "credentials" && ev.Credential != 0:
		drop(func(k [3]int64) bool { return k[1] == ev.Credential })
	case ev.Table == "repos" && ev.Repo != 0:
		drop(func(k [3]int64) bool { return k[2] == ev.Repo })
	default: // a team's grant or membership change reaches every member
		clear(z.cache)
	}
}

// Flush drops every cached role.
func (z *Authorizer) Flush() {
	z.mu.Lock()
	clear(z.cache)
	z.mu.Unlock()
}
