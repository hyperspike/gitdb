package grpc

import (
	"testing"

	"github.com/hyperspike/gitdb/internal/certs"
	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
)

// Every node RPC names the roles that may call it; one missing would be refused to everyone.
func TestMethodRolesCoverEveryRPC(t *testing.T) {
	var all []string
	for _, m := range nodev1.ControlService_ServiceDesc.Methods {
		all = append(all, "/"+nodev1.ControlService_ServiceDesc.ServiceName+"/"+m.MethodName)
	}
	for _, s := range nodev1.BulkService_ServiceDesc.Streams {
		all = append(all, "/"+nodev1.BulkService_ServiceDesc.ServiceName+"/"+s.StreamName)
	}
	for _, m := range all {
		if len(methodRoles[m]) == 0 {
			t.Errorf("%s has no roles in methodRoles", m)
		}
	}
	if len(methodRoles) != len(all) {
		t.Errorf("methodRoles has %d entries, the services %d RPCs", len(methodRoles), len(all))
	}
}

// The public API's reads (M5.R1) are the router's alone on a node's read listener.
func TestReadAPIRouterOnly(t *testing.T) {
	got := rolesFor(gitv1.CommitService_GetCommit_FullMethodName)
	if len(got) != 1 || got[0] != certs.RoleRouter {
		t.Fatalf("rolesFor(GetCommit) = %v, want router only", got)
	}
	if rolesFor("/gitdb.gitx.v1.Foo/Bar") != nil {
		t.Fatal("a look-alike package got roles")
	}
}
