// Package pktline reads and writes git's pkt-line framing (gitprotocol-common(5)), side-band
// multiplexing, and capability lists. The reader handles untrusted input before
// authentication, so it never allocates more than one packet and rejects anything malformed.
package pktline

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// MaxPacket is the largest packet including its 4-byte length (LARGE_PACKET_MAX).
const MaxPacket = 65520

// MaxPayload is the largest payload of one packet.
const MaxPayload = MaxPacket - 4

// Kind is a packet's type.
type Kind int

const (
	// Data is a normal packet with a payload.
	Data Kind = iota
	// Flush is 0000: the end of a message section.
	Flush
	// Delim is 0001: separates sections in protocol v2.
	Delim
	// ResponseEnd is 0002: the end of a stateless-connect response.
	ResponseEnd
)

func (k Kind) String() string {
	return [...]string{"data", "flush", "delim", "response-end"}[k]
}

// ErrMalformed is returned for a packet that doesn't follow the framing.
var ErrMalformed = errors.New("pktline: malformed packet")

// Reader reads packets.
type Reader struct {
	r   io.Reader
	buf [MaxPacket]byte
}

// NewReader returns a Reader on r.
func NewReader(r io.Reader) *Reader { return &Reader{r: r} }

// Read returns the next packet. The payload is valid until the next Read. io.EOF means the
// stream ended cleanly between packets; a stream ending inside one is io.ErrUnexpectedEOF.
func (r *Reader) Read() (Kind, []byte, error) {
	if _, err := io.ReadFull(r.r, r.buf[:4]); err != nil {
		return 0, nil, err
	}
	n, err := strconv.ParseUint(string(r.buf[:4]), 16, 16)
	if err != nil || !isHex(r.buf[:4]) {
		return 0, nil, fmt.Errorf("%w: bad length %q", ErrMalformed, r.buf[:4])
	}
	switch n {
	case 0:
		return Flush, nil, nil
	case 1:
		return Delim, nil, nil
	case 2:
		return ResponseEnd, nil, nil
	case 3:
		return 0, nil, fmt.Errorf("%w: length 3", ErrMalformed)
	}
	if n > MaxPacket {
		return 0, nil, fmt.Errorf("%w: length %d over %d", ErrMalformed, n, MaxPacket)
	}
	p := r.buf[4:n]
	if _, err := io.ReadFull(r.r, p); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return Data, p, nil
}

// ReadLine reads a data packet and strips one trailing newline. A flush is reported as
// (nil, Flush); other control packets are errors.
func (r *Reader) ReadLine() ([]byte, Kind, error) {
	k, p, err := r.Read()
	if err != nil {
		return nil, k, err
	}
	if k != Data && k != Flush {
		return nil, k, fmt.Errorf("%w: unexpected %s", ErrMalformed, k)
	}
	return bytes.TrimSuffix(p, []byte("\n")), k, nil
}

func isHex(b []byte) bool {
	for _, c := range b {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Writer writes packets.
type Writer struct {
	w   io.Writer
	err error
}

// NewWriter returns a Writer on w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// Err returns the first write error.
func (w *Writer) Err() error { return w.err }

func (w *Writer) write(b []byte) {
	if w.err == nil {
		_, w.err = w.w.Write(b)
	}
}

// Data writes one packet; p must fit in MaxPayload.
func (w *Writer) Data(p []byte) error {
	if len(p) > MaxPayload {
		return fmt.Errorf("pktline: payload of %d bytes over %d", len(p), MaxPayload)
	}
	var hdr [4]byte
	writeLen(hdr[:], len(p)+4)
	buf := make([]byte, 0, len(p)+4)
	buf = append(append(buf, hdr[:]...), p...)
	w.write(buf)
	return w.err
}

// Line writes a formatted line ending in a newline.
func (w *Writer) Line(format string, args ...any) error {
	s := fmt.Sprintf(format, args...)
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return w.Data([]byte(s))
}

// Raw writes bytes that are already framed as pkt-lines.
func (w *Writer) Raw(framed []byte) error { w.write(framed); return w.err }

// Flush writes 0000.
func (w *Writer) Flush() error { w.write([]byte("0000")); return w.err }

// Delim writes 0001.
func (w *Writer) Delim() error { w.write([]byte("0001")); return w.err }

// ResponseEnd writes 0002.
func (w *Writer) ResponseEnd() error { w.write([]byte("0002")); return w.err }

func writeLen(dst []byte, n int) {
	const hex = "0123456789abcdef"
	dst[0], dst[1], dst[2], dst[3] = hex[n>>12&0xf], hex[n>>8&0xf], hex[n>>4&0xf], hex[n&0xf]
}

// Side-band channels (side-band-64k).
const (
	BandData     = 1
	BandProgress = 2
	BandError    = 3
)

// Sideband writes to one side-band channel, splitting writes into packets.
type Sideband struct {
	w    *Writer
	band byte
}

// NewSideband returns an io.Writer for band on w.
func NewSideband(w *Writer, band byte) *Sideband { return &Sideband{w: w, band: band} }

func (s *Sideband) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		k := min(len(p), MaxPayload-1)
		buf := make([]byte, 0, k+1)
		if err := s.w.Data(append(append(buf, s.band), p[:k]...)); err != nil {
			return n, err
		}
		n, p = n+k, p[k:]
	}
	return n, nil
}

// Capabilities is a parsed capability list ("report-status side-band-64k agent=git/2.45").
type Capabilities map[string]string

// ParseCapabilities parses a space-separated capability list.
func ParseCapabilities(s string) Capabilities {
	c := Capabilities{}
	for f := range strings.FieldsSeq(s) {
		k, v, _ := strings.Cut(f, "=")
		c[k] = v
	}
	return c
}

// Has reports whether a capability is present.
func (c Capabilities) Has(name string) bool { _, ok := c[name]; return ok }

// SplitCapabilities splits "<line>\0<caps>" into its line and capabilities.
func SplitCapabilities(p []byte) ([]byte, Capabilities) {
	line, caps, ok := bytes.Cut(p, []byte{0})
	if !ok {
		return p, nil
	}
	return line, ParseCapabilities(string(caps))
}
