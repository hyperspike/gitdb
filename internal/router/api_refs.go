package router

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hyperspike/gitdb/internal/auth"
	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/transport"
)

// refServer is RefService, answered from PostgreSQL (M5.R2): refs and the generation they
// are at come from one statement (RefsPage), so a response's generation names exactly its
// refs.
type refServer struct {
	gitv1.UnimplementedRefServiceServer
	r *Router
}

type repositoryServer struct {
	gitv1.UnimplementedRepositoryServiceServer
	r *Router
}

// maxRefTokenLag bounds how many generations a ListRefs page token may be behind: a later
// page is rebuilt by undoing ref_log back to the token's generation.
const maxRefTokenLag = 1000

type refToken struct {
	Gen   int64  `json:"g"`
	After string `json:"a"`
}

func (t refToken) encode() string {
	b, _ := json.Marshal(t)
	return base64.RawURLEncoding.EncodeToString(b)
}

func header(repo Repo, gen transport.Generation) *gitv1.ResponseHeader {
	return &gitv1.ResponseHeader{Generation: int64(gen), RepositoryId: int64(repo.ID)}
}

func apiRef(r Ref) *gitv1.Ref { return &gitv1.Ref{Name: r.Name, Target: hex.EncodeToString(r.Target)} }

func (s refServer) storeErr(ctx context.Context, err error) error {
	if errors.Is(err, ErrNotFound) {
		return status.Error(codes.NotFound, "repository not found")
	}
	return s.r.apiInternal(ctx, "read refs", err)
}

func (s refServer) ListRefs(ctx context.Context, req *gitv1.ListRefsRequest) (*gitv1.ListRefsResponse, error) {
	for _, p := range req.GetPrefixes() {
		if p == "" || strings.ContainsRune(p, 0) {
			return nil, status.Error(codes.InvalidArgument, "bad prefix")
		}
	}
	var tok *refToken
	if t := req.GetPage().GetToken(); t != "" {
		b, err := base64.RawURLEncoding.DecodeString(t)
		tok = &refToken{}
		if err != nil || json.Unmarshal(b, tok) != nil || tok.Gen < 0 {
			return nil, status.Error(codes.InvalidArgument, "bad page token")
		}
	}
	ctx, repo, err := s.r.apiOpen(ctx, req.GetHeader(), auth.Read)
	if err != nil {
		return nil, err
	}
	size := int(req.GetPage().GetSize())
	switch {
	case size <= 0:
		size = 100
	case size > 1000:
		size = 1000
	}
	after := ""
	if tok != nil {
		after = tok.After
	}
	gen, refs, err := s.r.cfg.Store.RefsPage(ctx, repo, req.GetPrefixes(), after, size+1)
	if err != nil {
		return nil, s.storeErr(ctx, err)
	}
	if tok != nil && gen != transport.Generation(tok.Gen) {
		if gen < transport.Generation(tok.Gen) {
			return nil, status.Error(codes.NotFound, "page token expired")
		}
		if gen, refs, err = s.refsAt(ctx, repo, req.GetPrefixes(), transport.Generation(tok.Gen)); err != nil {
			return nil, err
		}
		refs = refsAfter(refs, after, size+1)
	}
	resp := &gitv1.ListRefsResponse{Header: header(repo, gen)}
	if len(refs) > size {
		refs = refs[:size]
		resp.NextPageToken = refToken{Gen: int64(gen), After: refs[size-1].Name}.encode()
	}
	for _, r := range refs {
		resp.Refs = append(resp.Refs, apiRef(r))
	}
	return resp, nil
}

// refsAt rebuilds the refs under prefixes as they were at generation gen, by undoing the
// ref_log rows after it, newest first.
func (s refServer) refsAt(ctx context.Context, repo Repo, prefixes []string, gen transport.Generation) (transport.Generation, []Ref, error) {
	cur, refs, err := s.r.cfg.Store.RefsPage(ctx, repo, prefixes, "", 0)
	if err != nil {
		return 0, nil, s.storeErr(ctx, err)
	}
	logs, err := s.r.cfg.Store.RefLogAfter(ctx, repo, gen, maxRefTokenLag)
	if errors.Is(err, ErrTooFarBack) {
		return 0, nil, status.Error(codes.NotFound, "page token expired")
	}
	if err != nil {
		return 0, nil, s.storeErr(ctx, err)
	}
	m := make(map[string][]byte, len(refs))
	for _, r := range refs {
		m[r.Name] = r.Target
	}
	for i := len(logs) - 1; i >= 0; i-- {
		if logs[i].Generation > cur {
			continue // committed after RefsPage read: not in refs yet
		}
		for _, u := range logs[i].Updates {
			if !hasPrefix(u.Name, prefixes) {
				continue
			}
			if u.Old == "" {
				delete(m, u.Name)
				continue
			}
			old, err := hex.DecodeString(u.Old)
			if err != nil {
				return 0, nil, s.storeErr(ctx, err)
			}
			m[u.Name] = old
		}
	}
	out := make([]Ref, 0, len(m))
	for name, t := range m {
		out = append(out, Ref{Name: name, Target: t})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return gen, out, nil
}

func hasPrefix(name string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func refsAfter(refs []Ref, after string, limit int) []Ref {
	i := sort.Search(len(refs), func(i int) bool { return refs[i].Name > after })
	refs = refs[i:]
	if len(refs) > limit {
		refs = refs[:limit]
	}
	return refs
}

// exact reads one ref by full name: the first ref under the name as a prefix is the name
// itself when it exists, since every other one sorts after it.
func (s refServer) exact(ctx context.Context, h *gitv1.ReadHeader, name string) (Repo, transport.Generation, *Ref, error) {
	ctx, repo, err := s.r.apiOpen(ctx, h, auth.Read)
	if err != nil {
		return Repo{}, 0, nil, err
	}
	gen, refs, err := s.r.cfg.Store.RefsPage(ctx, repo, []string{name}, "", 1)
	if err != nil {
		return Repo{}, 0, nil, s.storeErr(ctx, err)
	}
	if len(refs) == 1 && refs[0].Name == name {
		return repo, gen, &refs[0], nil
	}
	return repo, gen, nil, nil
}

func fullName(name, prefix string) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) {
		return "", status.Error(codes.InvalidArgument, "name is required")
	}
	if strings.HasPrefix(name, "refs/") {
		if !strings.HasPrefix(name, prefix) {
			return "", status.Errorf(codes.InvalidArgument, "%q is not under %s", name, prefix)
		}
		return name, nil
	}
	return prefix + name, nil
}

func (s refServer) FindBranch(ctx context.Context, req *gitv1.FindBranchRequest) (*gitv1.FindBranchResponse, error) {
	name, err := fullName(req.GetName(), "refs/heads/")
	if err != nil {
		return nil, err
	}
	repo, gen, ref, err := s.exact(ctx, req.GetHeader(), name)
	if err != nil {
		return nil, err
	}
	if ref == nil {
		return nil, status.Errorf(codes.NotFound, "branch %q", req.GetName())
	}
	return &gitv1.FindBranchResponse{Header: header(repo, gen), Ref: apiRef(*ref)}, nil
}

func (s refServer) FindTag(ctx context.Context, req *gitv1.FindTagRequest) (*gitv1.FindTagResponse, error) {
	name, err := fullName(req.GetName(), "refs/tags/")
	if err != nil {
		return nil, err
	}
	repo, gen, ref, err := s.exact(ctx, req.GetHeader(), name)
	if err != nil {
		return nil, err
	}
	if ref == nil {
		return nil, status.Errorf(codes.NotFound, "tag %q", req.GetName())
	}
	return &gitv1.FindTagResponse{Header: header(repo, gen), Ref: apiRef(*ref)}, nil
}

func (s refServer) FindDefaultBranch(ctx context.Context, req *gitv1.FindDefaultBranchRequest) (*gitv1.FindDefaultBranchResponse, error) {
	ctx, repo, err := s.r.apiOpen(ctx, req.GetHeader(), auth.Read)
	if err != nil {
		return nil, err
	}
	gen, refs, err := s.r.cfg.Store.RefsPage(ctx, repo, []string{repo.Head}, "", 1)
	if err != nil {
		return nil, s.storeErr(ctx, err)
	}
	ref := &gitv1.Ref{Name: repo.Head}
	if len(refs) == 1 && refs[0].Name == repo.Head {
		ref = apiRef(refs[0])
	}
	return &gitv1.FindDefaultBranchResponse{Header: header(repo, gen), Ref: ref}, nil
}

func (s refServer) RefExists(ctx context.Context, req *gitv1.RefExistsRequest) (*gitv1.RefExistsResponse, error) {
	if !strings.HasPrefix(req.GetName(), "refs/") && req.GetName() != "HEAD" {
		return nil, status.Error(codes.InvalidArgument, "name must be a full ref name")
	}
	repo, gen, ref, err := s.exact(ctx, req.GetHeader(), req.GetName())
	if err != nil {
		return nil, err
	}
	return &gitv1.RefExistsResponse{Header: header(repo, gen), Exists: ref != nil}, nil
}

func (s repositoryServer) Exists(ctx context.Context, req *gitv1.ExistsRequest) (*gitv1.ExistsResponse, error) {
	_, repo, err := s.r.apiOpen(ctx, req.GetHeader(), auth.Read)
	switch status.Code(err) {
	case codes.OK:
		return &gitv1.ExistsResponse{Header: header(repo, repo.Generation), Exists: true}, nil
	case codes.NotFound, codes.Unauthenticated:
		return &gitv1.ExistsResponse{Header: &gitv1.ResponseHeader{}}, nil
	}
	return nil, err
}

func (s repositoryServer) ObjectFormat(ctx context.Context, req *gitv1.ObjectFormatRequest) (*gitv1.ObjectFormatResponse, error) {
	_, repo, err := s.r.apiOpen(ctx, req.GetHeader(), auth.Read)
	if err != nil {
		return nil, err
	}
	return &gitv1.ObjectFormatResponse{Header: header(repo, repo.Generation), Format: repo.ObjectFormat}, nil
}
