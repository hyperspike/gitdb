package grpc

import (
	"math"

	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/transport"
)

func commandsToPB(cs []transport.Command) []*nodev1.RefCommand {
	out := make([]*nodev1.RefCommand, len(cs))
	for i, c := range cs {
		out[i] = &nodev1.RefCommand{Name: c.Name, OldOid: c.Old, NewOid: c.New}
	}
	return out
}

func commandsFromPB(cs []*nodev1.RefCommand) []transport.Command {
	out := make([]transport.Command, len(cs))
	for i, c := range cs {
		out[i] = transport.Command{Name: c.GetName(), Old: c.GetOldOid(), New: c.GetNewOid()}
	}
	return out
}

func txidFromPB(b []byte) (transport.TxID, bool) {
	var t transport.TxID
	if len(b) != len(t) {
		return t, false
	}
	copy(t[:], b)
	return t, true
}

func objectFormatToPB(s string) nodev1.ObjectFormat {
	switch s {
	case "sha1":
		return nodev1.ObjectFormat_OBJECT_FORMAT_SHA1
	case "sha256":
		return nodev1.ObjectFormat_OBJECT_FORMAT_SHA256
	}
	return nodev1.ObjectFormat_OBJECT_FORMAT_UNSPECIFIED
}

func objectFormatFromPB(f nodev1.ObjectFormat) string {
	switch f {
	case nodev1.ObjectFormat_OBJECT_FORMAT_SHA1:
		return "sha1"
	case nodev1.ObjectFormat_OBJECT_FORMAT_SHA256:
		return "sha256"
	}
	return ""
}

func protectionToPB(s string) nodev1.ProtectionLevel {
	switch s {
	case "standard":
		return nodev1.ProtectionLevel_PROTECTION_LEVEL_STANDARD
	case "restricted":
		return nodev1.ProtectionLevel_PROTECTION_LEVEL_RESTRICTED
	case "regulated":
		return nodev1.ProtectionLevel_PROTECTION_LEVEL_REGULATED
	}
	return nodev1.ProtectionLevel_PROTECTION_LEVEL_UNSPECIFIED
}

func protectionFromPB(p nodev1.ProtectionLevel) string {
	switch p {
	case nodev1.ProtectionLevel_PROTECTION_LEVEL_STANDARD:
		return "standard"
	case nodev1.ProtectionLevel_PROTECTION_LEVEL_RESTRICTED:
		return "restricted"
	case nodev1.ProtectionLevel_PROTECTION_LEVEL_REGULATED:
		return "regulated"
	}
	return ""
}

func txnStateToPB(s transport.TxnState) nodev1.TxnState {
	switch s {
	case transport.TxnUnknown:
		return nodev1.TxnState_TXN_STATE_UNKNOWN
	case transport.TxnPrepared:
		return nodev1.TxnState_TXN_STATE_PREPARED
	case transport.TxnPromoted:
		return nodev1.TxnState_TXN_STATE_PROMOTED
	case transport.TxnAborted:
		return nodev1.TxnState_TXN_STATE_ABORTED
	}
	return nodev1.TxnState_TXN_STATE_UNSPECIFIED
}

func prepareHeaderToPB(h transport.PrepareHeader) *nodev1.PrepareHeader {
	return &nodev1.PrepareHeader{
		RepoId: int64(h.Repo), Txid: h.Tx[:], Commands: commandsToPB(h.Commands),
		ObjectFormat: objectFormatToPB(h.ObjectFormat), MaxInputSize: h.MaxInputSize, ImportHistory: h.Import,
	}
}

func hookRequestToPB(r transport.HookRequest) *nodev1.RunHooksRequest {
	return &nodev1.RunHooksRequest{
		RepoId: int64(r.Repo), Txid: r.Tx[:], Commands: commandsToPB(r.Commands),
		BlockForce: r.BlockForce, ProtectionLevel: protectionToPB(r.ProtectionLevel), KnownTips: r.KnownTips,
		PushOptions: r.PushOptions, Pusher: r.Pusher, RepoPath: r.RepoPath, Via: r.Via, AuthMethod: r.AuthMethod,
		ActingFor: r.ActingFor, CredentialId: r.CredentialID, DeployKey: r.DeployKey, PullRequest: pullRequestToPB(r.PullRequest),
		ImportHistory: r.Import,
	}
}

func hookRequestFromPB(r *nodev1.RunHooksRequest, tx transport.TxID) transport.HookRequest {
	return transport.HookRequest{
		Repo: transport.RepoID(r.GetRepoId()), Tx: tx, Commands: commandsFromPB(r.GetCommands()),
		BlockForce: r.GetBlockForce(), ProtectionLevel: protectionFromPB(r.GetProtectionLevel()), KnownTips: r.GetKnownTips(),
		PushOptions: r.GetPushOptions(), Pusher: r.GetPusher(), RepoPath: r.GetRepoPath(), Via: r.GetVia(), AuthMethod: r.GetAuthMethod(),
		ActingFor: r.GetActingFor(), CredentialID: r.GetCredentialId(), DeployKey: r.GetDeployKey(), PullRequest: pullRequestFromPB(r.GetPullRequest()),
		Import: r.GetImportHistory(),
	}
}

func pullRequestToPB(p *transport.PullRequest) *nodev1.PullRequestMerge {
	if p == nil {
		return nil
	}
	return &nodev1.PullRequestMerge{Number: p.Number, HeadOid: p.HeadOID, BaseOid: p.BaseOID, HeadRepositoryId: p.HeadRepositoryID}
}

func pullRequestFromPB(p *nodev1.PullRequestMerge) *transport.PullRequest {
	if p == nil {
		return nil
	}
	return &transport.PullRequest{Number: p.GetNumber(), HeadOID: p.GetHeadOid(), BaseOID: p.GetBaseOid(), HeadRepositoryID: p.GetHeadRepositoryId()}
}

func hookResultToPB(r transport.HookResult) *nodev1.RunHooksResponse {
	out := &nodev1.RunHooksResponse{ScanSkipped: r.ScanSkipped, SkipReason: r.SkipReason, Findings: findingsToPB(r.Findings)}
	for _, x := range r.Rejections {
		out.Rejections = append(out.Rejections, &nodev1.HookRejection{RefName: x.Ref, Reason: x.Reason, Message: x.Message})
	}
	return out
}

func findingsToPB(fs []transport.SecretFinding) []*nodev1.SecretFinding {
	var out []*nodev1.SecretFinding
	for _, f := range fs {
		out = append(out, &nodev1.SecretFinding{RuleId: f.RuleID, Fingerprint: f.Fingerprint, BlobOid: f.BlobOID,
			CommitOid: f.CommitOID, Path: f.Path, Category: f.Category, Line: int32(min(f.Line, math.MaxInt32)), //nolint:gosec // clamped
			TokenLookup: f.TokenLookup})
	}
	return out
}

func findingsFromPB(fs []*nodev1.SecretFinding) []transport.SecretFinding {
	var out []transport.SecretFinding
	for _, f := range fs {
		out = append(out, transport.SecretFinding{RuleID: f.GetRuleId(), Fingerprint: f.GetFingerprint(), BlobOID: f.GetBlobOid(),
			CommitOID: f.GetCommitOid(), Path: f.GetPath(), Category: f.GetCategory(), Line: int(f.GetLine()), TokenLookup: f.GetTokenLookup()})
	}
	return out
}

func hookResultFromPB(r *nodev1.RunHooksResponse) transport.HookResult {
	out := transport.HookResult{ScanSkipped: r.GetScanSkipped(), SkipReason: r.GetSkipReason(), Findings: findingsFromPB(r.GetFindings())}
	for _, x := range r.GetRejections() {
		out.Rejections = append(out.Rejections, transport.HookRejection{Ref: x.GetRefName(), Reason: x.GetReason(), Message: x.GetMessage()})
	}
	return out
}

func maintenanceTaskToPB(t transport.MaintenanceTask) nodev1.MaintenanceTask {
	switch t {
	case transport.MaintGeometricRepack:
		return nodev1.MaintenanceTask_MAINTENANCE_TASK_GEOMETRIC_REPACK
	case transport.MaintFullRepack:
		return nodev1.MaintenanceTask_MAINTENANCE_TASK_FULL_REPACK
	case transport.MaintCommitGraph:
		return nodev1.MaintenanceTask_MAINTENANCE_TASK_COMMIT_GRAPH
	case transport.MaintPrune:
		return nodev1.MaintenanceTask_MAINTENANCE_TASK_PRUNE
	case transport.MaintPackRefs:
		return nodev1.MaintenanceTask_MAINTENANCE_TASK_PACK_REFS
	}
	return nodev1.MaintenanceTask_MAINTENANCE_TASK_UNSPECIFIED
}

func maintenanceTaskFromPB(t nodev1.MaintenanceTask) transport.MaintenanceTask {
	switch t {
	case nodev1.MaintenanceTask_MAINTENANCE_TASK_GEOMETRIC_REPACK:
		return transport.MaintGeometricRepack
	case nodev1.MaintenanceTask_MAINTENANCE_TASK_FULL_REPACK:
		return transport.MaintFullRepack
	case nodev1.MaintenanceTask_MAINTENANCE_TASK_COMMIT_GRAPH:
		return transport.MaintCommitGraph
	case nodev1.MaintenanceTask_MAINTENANCE_TASK_PRUNE:
		return transport.MaintPrune
	case nodev1.MaintenanceTask_MAINTENANCE_TASK_PACK_REFS:
		return transport.MaintPackRefs
	}
	return 0
}
