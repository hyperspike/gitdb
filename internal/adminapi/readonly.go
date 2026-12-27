package adminapi

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/buildinfo"
)

// Instance is gitdb's read-only switch (0046) and the schema's version.
type Instance struct {
	ReadOnly bool
	Reason   string
	// Source says who turned it on: "hagane", "gitdb-admin", ...
	Source string
	SetBy  string
	// Since is when it last changed; zero before the first change.
	Since         time.Time
	SchemaVersion int32
	MinBinary     int32
}

// Version is AdminService.GetVersion's answer: this router's build, the schema it was built
// for, and the database's.
type Version struct {
	Version, Revision string
	// BinarySchema is the schema version this build knows.
	BinarySchema int32
	Instance
}

// SetReadOnly turns gitdb's read-only on (with a reason) or off. Site admins only.
func (a *API) SetReadOnly(ctx context.Context, actor *auth.Principal, on bool, reason, source string, force bool) (Instance, error) {
	if on && strings.TrimSpace(reason) == "" {
		return Instance{}, bad("want a reason")
	}
	return a.cfg.Store.SetReadOnly(ctx, actor, on, reason, source, force)
}

// Version returns this build's version, the schema's and the read-only switch. Site admins only.
func (a *API) Version(ctx context.Context, actor *auth.Principal) (Version, error) {
	in, err := a.cfg.Store.Instance(ctx, actor)
	if err != nil {
		return Version{}, err
	}
	v, rev := buildinfo.Get()
	return Version{Version: v, Revision: rev, BinarySchema: a.cfg.SchemaVersion, Instance: in}, nil
}

// readOnly returns the reason and true while gitdb is read-only.
func (a *API) readOnly(ctx context.Context) (string, bool) {
	if a.cfg.ReadOnly == nil {
		return "", false
	}
	return a.cfg.ReadOnly(ctx)
}

// ReadOnlyMessage is the refusal of a write while gitdb is read-only.
func ReadOnlyMessage(reason string) string {
	return "gitdb is read-only for maintenance: " + reason
}

// readOnlyAllowedHTTP are the REST writes served while gitdb is read-only: revoking a
// credential or disabling an issuer, which only take access away. Reads (GET) always are.
func readOnlyAllowedHTTP(r *http.Request) bool {
	switch {
	case r.Method == http.MethodGet, r.Method == http.MethodHead:
		return true
	case r.Method != http.MethodDelete:
		return false
	}
	p := r.URL.Path
	return strings.HasPrefix(p, "/api/v1/tokens/") || strings.HasPrefix(p, "/api/v1/ssh-keys/") ||
		(strings.HasPrefix(p, "/api/v1/issuers/") && strings.Count(p, "/") == 4)
}

// ReadOnlyAllowedRPC says whether AdminService method (its short name) is served while gitdb
// is read-only: reads, the switch itself, restore points (a quiet window is a good point to
// restore to) and the calls that only take access away. Every other method is refused.
func ReadOnlyAllowedRPC(method string) bool {
	switch method {
	case "SetReadOnly", "GetVersion", "CreateRestorePoint", "RevokeSSHKey", "DisableSSHCA", "UnlinkIdentity":
		return true
	}
	return strings.HasPrefix(method, "Get") || strings.HasPrefix(method, "List")
}
