package router

import (
	"context"
	"encoding/base64"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

// The git access stream (M5.E2) reads git_access as the ref event stream reads ref_log: the
// same batches, cursors, wake-ups and drain. Records name who read what, so a repository's
// readers may not stream them: a repository or an org needs an admin of the org, every org a
// site admin. Retention deletes old records; a cursor that lost some is OUT_OF_RANGE.

func (s eventServer) StreamGitAccess(req *gitv1.StreamGitAccessRequest, stream gitv1.EventService_StreamGitAccessServer) (err error) {
	r := s.r
	ctx, start := stream.Context(), time.Now()
	r.api.streams.Inc()
	defer func() {
		r.api.streams.Dec()
		r.observeAPI(ctx, gitv1.EventService_StreamGitAccess_FullMethodName, start, err, "")
	}()
	if err := r.draining(); err != nil {
		return err
	}
	var repo *gitv1.Repository
	var org *string
	switch x := req.GetScope().(type) {
	case *gitv1.StreamGitAccessRequest_Repository:
		repo = x.Repository
	case *gitv1.StreamGitAccessRequest_Org:
		org = &x.Org
	}
	ctx, q, err := s.scope(ctx, repo, org, false, func(ctx context.Context, q EventQuery) error {
		_, err := r.cfg.Store.GitAccessEvents(ctx, q)
		return err
	})
	if err != nil {
		return err
	}
	pruned, err := r.cfg.Store.GitAccessPruned(ctx)
	if err != nil {
		return r.apiInternal(ctx, "git access retention", err)
	}
	cur, err := r.startCursor(ctx, req.GetCursor(), req.GetStartAtNow(), pruned)
	if err != nil {
		return err
	}
	return streamEvents(ctx, r, r.gitAccess, q, cur, eventFeed[GitAccess, gitv1.GitAccess]{
		read: r.cfg.Store.GitAccessEvents,
		seq:  func(a GitAccess) int64 { return a.ID },
		conv: gitAccessMsg,
		send: func(recs []*gitv1.GitAccess, cursor string) error {
			return stream.Send(&gitv1.StreamGitAccessResponse{Records: recs, Cursor: cursor})
		},
		// A consumer that falls behind retention mid-stream would miss the records pruned
		// under it: each new batch checks.
		batch: func(ctx context.Context, cur eventCursor) error {
			pruned, err := r.cfg.Store.GitAccessPruned(ctx)
			if err != nil {
				return r.apiErr(ctx, "git access retention", err)
			}
			if pruned > 0 && cur.Lo <= pruned {
				return status.Error(codes.OutOfRange, "cursor is past retention; resync and start again from start_at_now")
			}
			return nil
		},
		what: "git access",
	})
}

// ListGitAccess pages through git access records, newest first.
func (s eventServer) ListGitAccess(ctx context.Context, req *gitv1.ListGitAccessRequest) (*gitv1.ListGitAccessResponse, error) {
	r := s.r
	var repo *gitv1.Repository
	var org *string
	switch x := req.GetScope().(type) {
	case *gitv1.ListGitAccessRequest_Repository:
		repo = x.Repository
	case *gitv1.ListGitAccessRequest_Org:
		org = &x.Org
	}
	size := int(req.GetPageSize())
	switch {
	case size < 0 || size > 1000:
		return nil, status.Error(codes.InvalidArgument, "page_size is at most 1000")
	case size == 0:
		size = 100
	}
	var before int64
	if t := req.GetPageToken(); t != "" {
		b, err := base64.RawURLEncoding.DecodeString(t)
		if err == nil {
			before, err = strconv.ParseInt(string(b), 10, 64)
		}
		if err != nil || before <= 0 {
			return nil, status.Error(codes.InvalidArgument, "malformed page_token")
		}
	}
	ctx, eq, err := s.scope(ctx, repo, org, false, func(ctx context.Context, q EventQuery) error {
		_, err := r.cfg.Store.ListGitAccess(ctx, GitAccessQuery{Actor: q.Actor, Limit: 0})
		return err
	})
	if err != nil {
		return nil, err
	}
	q := GitAccessQuery{Org: eq.Org, Repo: eq.Repo, Actor: eq.Actor, Principal: req.GetPrincipalId(), Outcome: req.GetOutcome(),
		Before: before, Limit: size + 1}
	if req.GetSince() != nil {
		q.Since = req.GetSince().AsTime()
	}
	if req.GetUntil() != nil {
		q.Until = req.GetUntil().AsTime()
	}
	rows, err := r.cfg.Store.ListGitAccess(ctx, q)
	if err != nil {
		return nil, r.apiErr(ctx, "list git access", err)
	}
	resp := &gitv1.ListGitAccessResponse{}
	if len(rows) > size {
		rows = rows[:size]
		resp.NextPageToken = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(rows[size-1].ID, 10)))
	}
	for _, a := range rows {
		resp.Records = append(resp.Records, gitAccessMsg(a))
	}
	return resp, nil
}

func gitAccessMsg(a GitAccess) *gitv1.GitAccess {
	return &gitv1.GitAccess{
		Id: a.ID, At: timestamppb.New(a.At), OrgId: a.Org, RepositoryId: int64(a.Repo), RepositoryPath: a.RepoPath,
		PrincipalId: a.Principal, CredentialId: a.Credential, AuthMethod: a.AuthMethod, ActingForPrincipalId: a.ActingFor,
		Transport: a.Transport, Service: a.Service, Kind: a.Kind, Wants: a.Wants, Haves: a.Haves, Shallow: a.Shallow, Filter: a.Filter,
		BytesIn: a.BytesIn, BytesOut: a.BytesOut, Duration: durationpb.New(a.Duration), Outcome: a.Outcome, Reason: a.Reason,
		Detail: a.Detail, Ref: a.Ref, ClientIp: a.ClientIP, UserAgent: a.UserAgent, GitProtocol: a.GitProtocol, Node: a.Node,
		TraceId: a.TraceID,
	}
}
