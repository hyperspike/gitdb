package gitapi

import (
	"bytes"
	"container/list"
	"context"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
)

type repositoryServer struct {
	gitv1.UnimplementedRepositoryServiceServer
	s *Server
}

func (rs repositoryServer) Size(ctx context.Context, req *gitv1.SizeRequest) (*gitv1.SizeResponse, error) {
	ctx, done, err := rs.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, err := rs.s.open(ctx, req.GetHeader(), nil)
	if err != nil {
		return nil, err
	}
	var total int64
	err = filepath.WalkDir(r.dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // a pack removed by a concurrent repack: skip it
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, toStatus(err)
	}
	return &gitv1.SizeResponse{Header: r.header(), Bytes: total}, nil
}

func (rs repositoryServer) Languages(ctx context.Context, req *gitv1.LanguagesRequest) (*gitv1.LanguagesResponse, error) {
	ctx, done, err := rs.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, _, root, err := rs.s.commitAndPath(ctx, req.GetHeader(), req.GetRevision(), nil)
	if err != nil {
		return nil, err
	}
	if langs, ok := rs.s.langs.get(root.GetId()); ok {
		return &gitv1.LanguagesResponse{Header: r.header(), Languages: langs}, nil
	}
	out, err := rs.s.run(ctx, r, "", "ls-tree", "-r", "-z", "-l", "--full-tree", "--end-of-options", root.GetId())
	if err != nil {
		return nil, toStatus(err)
	}
	entries, err := parseLsTree(out)
	if err != nil {
		return nil, toStatus(err)
	}
	langs := languages(entries)
	rs.s.langs.put(root.GetId(), langs)
	return &gitv1.LanguagesResponse{Header: r.header(), Languages: langs}, nil
}

// languages sums file sizes by language, leaving out vendored and generated paths and files
// whose extension says nothing. It is a small subset of what linguist knows, by extension.
func languages(entries []*gitv1.TreeEntry) []*gitv1.Language {
	bytesBy := map[string]int64{}
	var total int64
	for _, e := range entries {
		if !isBlob(e) || e.GetMode() == gitv1.EntryMode_ENTRY_MODE_SYMLINK || vendored(e.GetPath()) {
			continue
		}
		name := languageOf(e.GetPath())
		if name == "" {
			continue
		}
		bytesBy[name] += e.GetSize()
		total += e.GetSize()
	}
	out := make([]*gitv1.Language, 0, len(bytesBy))
	for name, n := range bytesBy {
		l := &gitv1.Language{Name: name, Bytes: n}
		if total > 0 {
			l.Share = float64(n) / float64(total)
		}
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GetBytes() != out[j].GetBytes() {
			return out[i].GetBytes() > out[j].GetBytes()
		}
		return out[i].GetName() < out[j].GetName()
	})
	return out
}

var vendorDirs = [][]byte{[]byte("vendor/"), []byte("node_modules/"), []byte("third_party/"), []byte("dist/"), []byte(".git/")}

func vendored(p []byte) bool {
	for _, d := range vendorDirs {
		if bytes.HasPrefix(p, d) || bytes.Contains(p, append([]byte("/"), d...)) {
			return true
		}
	}
	s := string(p)
	return strings.HasSuffix(s, ".min.js") || strings.HasSuffix(s, ".min.css") || strings.HasSuffix(s, ".pb.go") ||
		strings.HasSuffix(s, "_generated.go") || strings.HasSuffix(s, ".lock") || strings.HasSuffix(s, "-lock.json")
}

var byExt = map[string]string{
	".go": "Go", ".rs": "Rust", ".c": "C", ".h": "C", ".cc": "C++", ".cpp": "C++", ".cxx": "C++", ".hpp": "C++", ".hh": "C++",
	".java": "Java", ".kt": "Kotlin", ".kts": "Kotlin", ".scala": "Scala", ".clj": "Clojure", ".groovy": "Groovy",
	".js": "JavaScript", ".mjs": "JavaScript", ".cjs": "JavaScript", ".jsx": "JavaScript", ".ts": "TypeScript", ".tsx": "TypeScript",
	".vue": "Vue", ".svelte": "Svelte", ".py": "Python", ".rb": "Ruby", ".php": "PHP", ".pl": "Perl", ".pm": "Perl", ".lua": "Lua",
	".sh": "Shell", ".bash": "Shell", ".zsh": "Shell", ".ps1": "PowerShell", ".swift": "Swift", ".m": "Objective-C", ".mm": "Objective-C++",
	".cs": "C#", ".fs": "F#", ".vb": "Visual Basic", ".ex": "Elixir", ".exs": "Elixir", ".erl": "Erlang", ".hs": "Haskell", ".ml": "OCaml",
	".zig": "Zig", ".nim": "Nim", ".dart": "Dart", ".r": "R", ".jl": "Julia", ".sql": "SQL", ".proto": "Protocol Buffer",
	".html": "HTML", ".htm": "HTML", ".css": "CSS", ".scss": "SCSS", ".sass": "Sass", ".less": "Less",
	".tf": "HCL", ".hcl": "HCL", ".nix": "Nix", ".el": "Emacs Lisp", ".vim": "Vim Script", ".asm": "Assembly", ".s": "Assembly",
	".mk": "Makefile", ".cmake": "CMake", ".dockerfile": "Dockerfile",
}

var byName = map[string]string{"Makefile": "Makefile", "GNUmakefile": "Makefile", "Dockerfile": "Dockerfile", "CMakeLists.txt": "CMake"}

func languageOf(p []byte) string {
	base := path.Base(string(p))
	if l, ok := byName[base]; ok {
		return l
	}
	return byExt[strings.ToLower(path.Ext(base))]
}

// lruCache is a small least-recently-used cache.
type lruCache[V any] struct {
	mu    sync.Mutex
	max   int
	order *list.List
	items map[string]*list.Element
}

type lruItem[V any] struct {
	key string
	val V
}

func newLRU[V any](size int) *lruCache[V] {
	return &lruCache[V]{max: size, order: list.New(), items: map[string]*list.Element{}}
}

func (c *lruCache[V]) get(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[key]; ok {
		c.order.MoveToFront(e)
		return e.Value.(lruItem[V]).val, true
	}
	var zero V
	return zero, false
}

func (c *lruCache[V]) put(key string, val V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[key]; ok {
		e.Value = lruItem[V]{key, val}
		c.order.MoveToFront(e)
		return
	}
	c.items[key] = c.order.PushFront(lruItem[V]{key, val})
	for c.order.Len() > c.max {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.items, last.Value.(lruItem[V]).key)
	}
}
