package router

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/gitexec"
)

// packs builds real packs with git: full (with ofs-deltas), thin (ref-deltas against a base
// left out) and empty.
func packs(t *testing.T) map[string][]byte {
	t.Helper()
	ctx := context.Background()
	git, err := gitexec.New(ctx, gitexec.Options{Home: t.TempDir(), Client: true})
	if err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	run := func(stdin string, args ...string) []byte {
		t.Helper()
		var out bytes.Buffer
		full := append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)
		if err := git.Run(ctx, gitexec.Cmd{Dir: dir, Args: full, Stdin: strings.NewReader(stdin), Stdout: &out}); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	run("", "init", "-q")
	text := strings.Repeat("a line that deltas well\n", 2000)
	for i := range 4 {
		text += fmt.Sprintf("change %d\n", i)
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		noise := make([]byte, 100<<10)
		_, _ = rand.Read(noise)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("n%d", i)), noise, 0o600); err != nil {
			t.Fatal(err)
		}
		run("", "add", "-A")
		run("", "commit", "-q", "-m", fmt.Sprint(i))
	}
	return map[string][]byte{
		"full":  run("HEAD\n", "pack-objects", "--stdout", "--revs", "--delta-base-offset"),
		"thin":  run("HEAD\n^HEAD~1\n", "pack-objects", "--stdout", "--revs", "--thin"),
		"empty": run("", "pack-objects", "--stdout"),
	}
}

// chunked hands out b in random small pieces, then what's after it.
type chunked struct {
	b    []byte
	then io.Reader
}

func (c *chunked) Read(p []byte) (int, error) {
	if len(c.b) == 0 {
		return c.then.Read(p)
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(9000))
	k := min(len(p), len(c.b), int(n.Int64())+1)
	copy(p, c.b[:k])
	c.b = c.b[k:]
	return k, nil
}

// blocked never returns, like a channel the client keeps open, until ctx ends.
type blocked struct{ ctx context.Context }

func (b blocked) Read([]byte) (int, error) { <-b.ctx.Done(); return 0, b.ctx.Err() }

func TestPackEnd(t *testing.T) {
	for name, pack := range packs(t) {
		for _, after := range []string{"open", "eof"} {
			t.Run(name+"/"+after, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				var then io.Reader = blocked{ctx}
				if after == "eof" {
					then = strings.NewReader("")
				}
				got, err := io.ReadAll(packEnd(ctx, &chunked{b: pack, then: then}, 20))
				if err != nil {
					t.Fatalf("read: %v", err)
				}
				if !bytes.Equal(got, pack) {
					t.Fatalf("got %d bytes, want the %d-byte pack", len(got), len(pack))
				}
			})
		}
	}
}

func TestPackEndShortAndNotAPack(t *testing.T) {
	pack := packs(t)["full"]
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// A pack cut short ends where src does; index-pack on the nodes rejects it.
	short := pack[:len(pack)/2]
	got, err := io.ReadAll(packEnd(ctx, &chunked{b: short, then: strings.NewReader("")}, 20))
	if err != nil || !bytes.Equal(got, short) {
		t.Fatalf("short pack: %d bytes, %v", len(got), err)
	}
	// Something that isn't a pack is passed through to src's end.
	junk := []byte(strings.Repeat("not a pack ", 10000))
	got, err = io.ReadAll(packEnd(ctx, &chunked{b: junk, then: strings.NewReader("")}, 20))
	if err != nil || !bytes.Equal(got, junk) {
		t.Fatalf("junk: %d bytes, %v", len(got), err)
	}
	// An object that inflates past its declared size (a bomb) isn't inflated further: the
	// parser gives up and the stream passes through for index-pack to refuse.
	var bomb bytes.Buffer
	bomb.WriteString("PACK\x00\x00\x00\x02\x00\x00\x00\x01")
	bomb.WriteByte(3<<4 | 10) // a blob of 10 bytes
	zw := zlib.NewWriter(&bomb)
	_, _ = zw.Write(make([]byte, 1<<20))
	_ = zw.Close()
	bomb.Write(make([]byte, 20))
	got, err = io.ReadAll(packEnd(ctx, &chunked{b: bomb.Bytes(), then: strings.NewReader("")}, 20))
	if err != nil || !bytes.Equal(got, bomb.Bytes()) {
		t.Fatalf("bomb: %d bytes, %v", len(got), err)
	}
	// A context that ends stops a read that is waiting on src.
	c2, cancel2 := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel2()
	_, err = io.ReadAll(packEnd(c2, &chunked{b: short, then: blocked{c2}}, 20))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled: %v", err)
	}
}
