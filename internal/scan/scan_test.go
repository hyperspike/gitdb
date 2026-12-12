package scan_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/scan"
)

var (
	engineOnce sync.Once
	engine     *scan.Gitleaks
	engineErr  error
)

func gitleaks(t testing.TB) *scan.Gitleaks {
	t.Helper()
	engineOnce.Do(func() { engine, engineErr = scan.NewGitleaks() })
	if engineErr != nil {
		t.Fatal(engineErr)
	}
	return engine
}

// Test secrets are assembled at run time, so this file doesn't trip scanners itself.
func awsKey() string     { return "AKIA" + "Z7QW3RTY5UIOJPLK" }
func slackToken() string { return "xoxb-" + "263594206564-2343594206574-FGqddMF8t08v8N7Oq4i57vs1" }

type fakeSource struct {
	blobs   []scan.Blob
	content map[string]string
	commits []string // Commit calls
	delay   time.Duration
}

func (f *fakeSource) Blobs(context.Context) ([]scan.Blob, error) { return f.blobs, nil }

func (f *fakeSource) Read(ctx context.Context, oid string) (io.Reader, error) {
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return strings.NewReader(f.content[oid]), nil
}

func (f *fakeSource) Commit(_ context.Context, oid string) (string, error) {
	f.commits = append(f.commits, oid)
	return "c-" + oid, nil
}

func source(files map[string]string) *fakeSource {
	f := &fakeSource{content: map[string]string{}}
	for path, body := range files {
		oid := "b-" + path
		f.blobs = append(f.blobs, scan.Blob{OID: oid, Path: path, Size: int64(len(body))})
		f.content[oid] = body
	}
	return f
}

func TestEngineRules(t *testing.T) {
	g := gitleaks(t)
	live, _, err := auth.NewToken(auth.Personal)
	if err != nil {
		t.Fatal(err)
	}
	last := byte('A')
	if live[len(live)-1] == 'A' {
		last = 'B'
	}
	bad := live[:len(live)-1] + string(last) // breaks the CRC
	if bad == live {
		t.Fatal("bad token equals the live one")
	}
	for name, tc := range map[string]struct {
		text string
		rule string
		cat  scan.Category
	}{
		"aws":            {"aws_access_key_id = " + awsKey(), "aws-access-token", scan.Credential},
		"slack":          {"token: " + slackToken(), "slack-bot-token", scan.Credential},
		"gitdb token":    {"export GITDB_TOKEN=" + live, "gitdb-token", scan.GitDBToken},
		"ssn":            {`"ssn": "123-45-6789"`, "us-ssn", scan.PII},
		"card":           {"card_number = 4111 1111 1111 1111", "payment-card-number", scan.PII},
		"itar":           {"// ITAR-controlled: do not distribute", "export-itar", scan.ExportMarker},
		"ear":            {"Classification: ECCN 5D002", "export-ear", scan.ExportMarker},
		"export banner":  {"CONFIDENTIAL - EXPORT CONTROLLED", "export-controlled-banner", scan.ExportMarker},
		"cui":            {"CUI//SP-PRVCY", "cui-marking", scan.ExportMarker},
		"no label ssn":   {"version = 123-45-6789", "", ""},
		"bad luhn":       {"card_number = 4111 1111 1111 1112", "", ""},
		"bad token crc":  {"x = " + bad, "", ""},
		"plain code":     {"func main() { fmt.Println(\"hello\") }", "", ""},
		"word itar only": {"var itar = 3", "", ""},
	} {
		var got []scan.Match
		for _, m := range g.Scan(context.Background(), []byte("line one\n"+tc.text+"\n")) {
			if m.Category != scan.Generic { // the generic rule may also fire; it's tested below
				got = append(got, m)
			}
		}
		if tc.rule == "" {
			if len(got) != 0 {
				t.Errorf("%s: unexpected %+v", name, got)
			}
			continue
		}
		if len(got) == 0 || got[0].RuleID != tc.rule || got[0].Category != tc.cat || got[0].Line != 2 {
			t.Errorf("%s: got %+v, want %s/%s on line 2", name, got, tc.rule, tc.cat)
		}
	}
	if g.Version() == "" {
		t.Fatal("no version")
	}
}

func TestScanner(t *testing.T) {
	g := gitleaks(t)
	key := []byte("k")
	tok, _, _ := auth.NewToken(auth.Service)
	src := source(map[string]string{
		"README.md":   "# hello\n",
		"config.env":  "AWS_ACCESS_KEY_ID=" + awsKey() + "\n",
		"deploy.sh":   "curl -H 'Authorization: Bearer " + tok + "' https://git\n",
		"logo.png":    "\x89PNG\x00\x00" + awsKey(),
		"big.txt":     strings.Repeat("x", 200) + awsKey(),
		"dup/env.cfg": "AWS_ACCESS_KEY_ID=" + awsKey() + "\n",
	})
	// The same content twice is one blob.
	src.blobs = append(src.blobs, scan.Blob{OID: "b-config.env", Path: "copy/config.env", Size: 10})
	s := &scan.Scanner{Engine: g, Key: key, Limits: scan.Limits{MaxBlob: 150}}
	res, err := s.Scan(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != "" || res.Oversize != 1 || res.Binary != 1 || res.Scanned != 4 {
		t.Fatalf("result %+v", res)
	}
	byPath := map[string]scan.Finding{}
	for _, f := range res.Findings {
		byPath[f.Path] = f
		if bytes.Contains(f.Fingerprint, []byte(awsKey())) || f.CommitOID != "c-"+f.BlobOID {
			t.Fatalf("finding %+v", f)
		}
	}
	if len(byPath) != 3 || byPath["config.env"].RuleID != "aws-access-token" || byPath["deploy.sh"].Category != scan.GitDBToken {
		t.Fatalf("findings %+v", res.Findings)
	}
	if !bytes.Equal(byPath["config.env"].Fingerprint, byPath["dup/env.cfg"].Fingerprint) {
		t.Fatal("same secret, different fingerprints")
	}
	if l := byPath["deploy.sh"].TokenLookup; !bytes.Equal(l, auth.Lookup(tok)) {
		t.Fatal("token lookup isn't sha256(token)")
	}
	if len(src.commits) != 3 {
		t.Fatalf("attribution ran for %v; want hits only", src.commits)
	}
	other, _ := (&scan.Scanner{Engine: g, Key: []byte("other")}).Scan(context.Background(), source(map[string]string{"a": "id=" + awsKey()}))
	if bytes.Equal(other.Findings[0].Fingerprint, byPath["config.env"].Fingerprint) {
		t.Fatal("fingerprint doesn't depend on the key")
	}

	// Caps.
	many := map[string]string{}
	for i := range 5 {
		many[fmt.Sprint("f", i)] = "line\nline\nline\n"
	}
	for name, tc := range map[string]struct {
		lim  scan.Limits
		want string
	}{
		"paths":  {scan.Limits{MaxPaths: 4}, scan.SkipPaths},
		"lines":  {scan.Limits{MaxLines: 10}, scan.SkipLines},
		"within": {scan.Limits{MaxPaths: 5, MaxLines: 20}, ""},
	} {
		res, err := (&scan.Scanner{Engine: g, Key: key, Limits: tc.lim}).Scan(context.Background(), source(many))
		if err != nil || res.Skipped != tc.want {
			t.Errorf("%s: skipped %q, %v; want %q", name, res.Skipped, err, tc.want)
		}
	}
	// Budget: hits made before it ran out are kept and attributed.
	slow := source(map[string]string{"a": "id=" + awsKey(), "b": "x", "c": "y", "d": "z"})
	slow.blobs = []scan.Blob{slow.blobs[0], slow.blobs[1], slow.blobs[2], slow.blobs[3]}
	slow.delay = 30 * time.Millisecond
	res, err = (&scan.Scanner{Engine: g, Key: key, Limits: scan.Limits{Budget: 70 * time.Millisecond}}).Scan(context.Background(), slow)
	if err != nil || res.Skipped != scan.SkipBudget || res.Scanned == 4 {
		t.Fatalf("budget: %+v %v", res, err)
	}
	// The caller cancelling is an error, not a skip.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (&scan.Scanner{Engine: g, Key: key, Limits: scan.Limits{Budget: time.Second}}).Scan(ctx, slow); err == nil {
		t.Fatal("cancelled scan returned no error")
	}
}

// BenchmarkGitleaks measures engine throughput on source-like text (no hits), for sizing
// secret_scan_budget against secret_scan_max_lines.
func BenchmarkGitleaks(b *testing.B) {
	g := gitleaks(b)
	var buf bytes.Buffer
	for i := 0; buf.Len() < 1<<20; i++ {
		fmt.Fprintf(&buf, "func handler%d(w http.ResponseWriter, r *http.Request) {\n\tid := r.URL.Query().Get(\"id\") // %d\n\tfmt.Fprintf(w, \"ok %%s\", id)\n}\n", i, i*7919)
	}
	body := buf.Bytes()
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for range b.N {
		g.Scan(context.Background(), body)
	}
}
