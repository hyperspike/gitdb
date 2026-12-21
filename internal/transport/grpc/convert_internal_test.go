package grpc

import (
	"reflect"
	"testing"

	"github.com/hyperspike/gitdb/internal/transport"
)

// Every HookRequest field crosses the node protocol: one a conversion drops fails here.
func TestHookRequestRoundTrip(t *testing.T) {
	in := transport.HookRequest{
		Repo: 7, Tx: transport.TxID{1, 2, 3},
		Commands:   []transport.Command{{Name: "refs/heads/main", Old: make([]byte, 20), New: append(make([]byte, 19), 1)}},
		BlockForce: []string{"refs/heads/main"}, ProtectionLevel: "restricted", KnownTips: [][]byte{{9}},
		PushOptions: []string{"ci.skip"}, Pusher: 3, RepoPath: "acme/api", Via: "api", AuthMethod: "token",
		ActingFor: 9, CredentialID: 11, DeployKey: true,
		PullRequest: &transport.PullRequest{Number: 7, HeadOID: "aa", BaseOID: "bb", HeadRepositoryID: 4},
	}
	out := hookRequestFromPB(hookRequestToPB(in), in.Tx)
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("round trip:\n got %+v\nwant %+v", out, in)
	}
}
