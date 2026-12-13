package pktline

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b)
	_ = w.Line("# service=git-upload-pack")
	_ = w.Flush()
	_ = w.Data([]byte("abc"))
	_ = w.Delim()
	_ = w.ResponseEnd()
	if w.Err() != nil {
		t.Fatal(w.Err())
	}
	if got := b.String(); got != "001e# service=git-upload-pack\n00000007abc00010002" {
		t.Fatalf("wire = %q", got)
	}
	r := NewReader(&b)
	line, k, err := r.ReadLine()
	if err != nil || k != Data || string(line) != "# service=git-upload-pack" {
		t.Fatalf("%q %v %v", line, k, err)
	}
	for _, want := range []Kind{Flush, Data, Delim, ResponseEnd} {
		if k, _, err := r.Read(); err != nil || k != want {
			t.Fatalf("got %v %v, want %v", k, err, want)
		}
	}
	if _, _, err := r.Read(); !errors.Is(err, io.EOF) {
		t.Fatalf("end: %v", err)
	}
}

func TestMalformed(t *testing.T) {
	for _, in := range []string{"zzzz", "0003", "FFFF", "fff1" + strings.Repeat("x", 10), "0009abc", "00"} {
		_, _, err := NewReader(strings.NewReader(in)).Read()
		if err == nil {
			t.Errorf("%q accepted", in)
		}
	}
	if err := NewWriter(io.Discard).Data(make([]byte, MaxPayload+1)); err == nil {
		t.Error("oversized payload written")
	}
}

func TestSideband(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b)
	big := bytes.Repeat([]byte("x"), MaxPayload*2)
	if n, err := NewSideband(w, BandData).Write(big); err != nil || n != len(big) {
		t.Fatal(n, err)
	}
	r := NewReader(&b)
	var got []byte
	for {
		k, p, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || k != Data || p[0] != BandData || len(p) > MaxPayload {
			t.Fatalf("%v %v %d", k, err, len(p))
		}
		got = append(got, p[1:]...)
	}
	if !bytes.Equal(got, big) {
		t.Fatal("payload mismatch")
	}
}

func TestCapabilities(t *testing.T) {
	line, caps := SplitCapabilities([]byte("0000 1111 refs/heads/main\x00report-status side-band-64k agent=git/2.45.0 object-format=sha1"))
	if string(line) != "0000 1111 refs/heads/main" || !caps.Has("report-status") || caps["agent"] != "git/2.45.0" || caps.Has("atomic") {
		t.Fatalf("%q %v", line, caps)
	}
	if _, caps := SplitCapabilities([]byte("no caps")); caps != nil {
		t.Fatal(caps)
	}
}

func FuzzReader(f *testing.F) {
	for _, s := range []string{"0000", "0001", "0006a\n", "0009abcde", "ffff", "000", "0004", "001e# service=git-upload-pack\n0000"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		r := NewReader(bytes.NewReader(in))
		for range 1000 {
			k, p, err := r.Read()
			if err != nil {
				return
			}
			if k != Data && p != nil {
				t.Fatalf("control packet with payload")
			}
			if len(p) > MaxPayload {
				t.Fatalf("payload of %d", len(p))
			}
			_, _ = SplitCapabilities(p)
		}
	})
}

// Capability lists (M4.X2) parse without panicking, and each parsed name came from the input.
func FuzzParseCapabilities(f *testing.F) {
	for _, s := range []string{"report-status side-band-64k agent=git/2.45", "object-format=sha256 push-options", "", " ", "a=b=c", "=\x00"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for k, v := range ParseCapabilities(s) {
			if strings.ContainsAny(k, " \t\n") || !strings.Contains(s, k+"="+v) && (v != "" || !strings.Contains(s, k)) {
				t.Fatalf("%q gave capability %q=%q", s, k, v)
			}
		}
	})
}
