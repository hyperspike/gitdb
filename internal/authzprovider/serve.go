package authzprovider

import (
	"context"
	"errors"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	authzv1 "github.com/hyperspike/gitdb/api/gen/gitdb/authz/v1"
)

// Handler decides requests, for a provider written in Go (and for tests): the forge's side.
type Handler interface {
	Check(ctx context.Context, r Request) (Decision, time.Duration, error)
}

// LFSHandler is a Handler that also serves Git LFS: LFSAuthenticate returns ErrDenied to refuse.
type LFSHandler interface {
	LFSAuthenticate(ctx context.Context, r Request) (LFSAuth, error)
}

// ExchangeHandler is a Handler that counts exchanges (CountExchange): its Check sets
// Decision.Count on the allows whose exchanges it counts.
type ExchangeHandler interface {
	CountExchange(ctx context.Context, r Request, x Exchange) (Decision, error)
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(ctx context.Context, r Request) (Decision, time.Duration, error)

// Check implements Handler.
func (f HandlerFunc) Check(ctx context.Context, r Request) (Decision, time.Duration, error) {
	return f(ctx, r)
}

// Server serves AuthzProviderService from a Handler; Invalidate sends to every watcher.
type Server struct {
	authzv1.UnimplementedAuthzProviderServiceServer
	h Handler

	mu       sync.Mutex
	watchers map[chan *authzv1.Invalidation]struct{}
}

// Register serves h on g and returns the server, for Invalidate.
func Register(g grpc.ServiceRegistrar, h Handler) *Server {
	s := &Server{h: h, watchers: map[chan *authzv1.Invalidation]struct{}{}}
	authzv1.RegisterAuthzProviderServiceServer(g, s)
	return s
}

// Check implements authzv1.AuthzProviderServiceServer.
func (s *Server) Check(ctx context.Context, req *authzv1.CheckRequest) (*authzv1.CheckResponse, error) {
	d, ttl, err := s.h.Check(ctx, fromProto(req))
	if err != nil {
		return nil, err
	}
	return &authzv1.CheckResponse{Allow: d.Allow, Reason: d.Reason, Ttl: durationpb.New(ttl), CountExchanges: d.Count}, nil
}

// CountExchange implements authzv1.AuthzProviderServiceServer.
func (s *Server) CountExchange(ctx context.Context, req *authzv1.CountExchangeRequest) (*authzv1.CountExchangeResponse, error) {
	h, ok := s.h.(ExchangeHandler)
	if !ok {
		return nil, status.Error(codes.Unimplemented, "no exchanges counted here")
	}
	d, err := h.CountExchange(ctx, fromProto(req.GetCheck()), Exchange{Kind: req.GetKind(), Service: req.GetService(),
		Transport: req.GetTransport(), Wants: req.GetWants(), Haves: req.GetHaves(), Shallow: req.GetShallow(), Filter: req.GetFilter(),
		GitProtocol: req.GetGitProtocol(), UserAgent: req.GetUserAgent()})
	if err != nil {
		return nil, err
	}
	return &authzv1.CountExchangeResponse{Allow: d.Allow, Reason: d.Reason}, nil
}

func fromProto(req *authzv1.CheckRequest) Request {
	return Request{Principal: req.GetPrincipalId(), Credential: req.GetCredentialId(),
		AuthMethod: req.GetAuthMethod(), Org: req.GetOrgId(), Repo: req.GetRepositoryId(),
		RepoPath: req.GetRepositoryPath(), Op: req.GetOp(), Ref: req.GetRef(), ActingFor: req.GetActingForPrincipalId(),
		PrincipalName: req.GetPrincipalName(), Subject: req.GetSubject(), ActingForName: req.GetActingForPrincipalName(), ClientIP: req.GetClientIp(),
		CountsExchanges: req.GetCountsExchanges()}
}

// LFSAuthenticate implements authzv1.AuthzProviderServiceServer.
func (s *Server) LFSAuthenticate(ctx context.Context, req *authzv1.LFSAuthenticateRequest) (*authzv1.LFSAuthenticateResponse, error) {
	h, ok := s.h.(LFSHandler)
	if !ok {
		return nil, status.Error(codes.Unimplemented, "no Git LFS here")
	}
	a, err := h.LFSAuthenticate(ctx, fromProto(req.GetCheck()))
	if errors.Is(err, ErrDenied) {
		return nil, status.Error(codes.PermissionDenied, "permission denied")
	}
	if err != nil {
		return nil, err
	}
	return &authzv1.LFSAuthenticateResponse{Href: a.Href, Header: a.Header, ExpiresIn: durationpb.New(a.ExpiresIn)}, nil
}

// Watch implements authzv1.AuthzProviderServiceServer.
func (s *Server) Watch(_ *authzv1.WatchRequest, st grpc.ServerStreamingServer[authzv1.WatchResponse]) error {
	ch := make(chan *authzv1.Invalidation, 64)
	s.mu.Lock()
	s.watchers[ch] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if _, ok := s.watchers[ch]; ok {
			delete(s.watchers, ch)
			close(ch)
		}
		s.mu.Unlock()
	}()
	for {
		select {
		case <-st.Context().Done():
			return nil
		case inv, ok := <-ch:
			if !ok {
				return status.Error(codes.Unavailable, "watcher fell behind; reconnect")
			}
			if err := st.Send(&authzv1.WatchResponse{Invalidation: inv}); err != nil {
				return err
			}
		}
	}
}

// Invalidate tells every watcher to drop matching answers. A watcher too far behind to take
// one more has its stream ended instead, so it can never miss one: its router clears
// everything when it reconnects.
func (s *Server) Invalidate(inv *authzv1.Invalidation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.watchers {
		select {
		case ch <- inv:
		default:
			delete(s.watchers, ch)
			close(ch)
		}
	}
}

// Watchers is how many routers are watching.
func (s *Server) Watchers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.watchers)
}
