package router

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/pktline"
	"github.com/hyperspike/gitdb/internal/transport"
)

// receivePackCaps are the capabilities the router advertises for receive-pack (M1.R3).
func receivePackCaps(objectFormat string) string {
	return "report-status side-band-64k atomic quiet delete-refs ofs-delta push-options object-format=" +
		objectFormat + " agent=" + Agent
}

func zeroID(objectFormat string) string {
	if objectFormat == "sha256" {
		return strings.Repeat("0", 64)
	}
	return strings.Repeat("0", 40)
}

// writeReceivePackAdvertisement writes the ref advertisement from PostgreSQL's refs (design
// §5.1 step 2).
func writeReceivePackAdvertisement(w *pktline.Writer, refs []Ref, objectFormat string) error {
	caps := receivePackCaps(objectFormat)
	if len(refs) == 0 {
		_ = w.Data([]byte(zeroID(objectFormat) + " capabilities^{}\x00" + caps + "\n"))
	}
	for i, ref := range refs {
		line := hex.EncodeToString(ref.Target) + " " + ref.Name
		if i == 0 {
			line += "\x00" + caps
		}
		_ = w.Data([]byte(line + "\n"))
	}
	return w.Flush()
}

// command is one ref update a client asked for.
type command struct {
	Old, New []byte // raw; all-zero means absent
	Name     string
	// Result is "" for ok, otherwise the ng reason.
	Result string
	// noop: deleting a ref that doesn't exist; reported ok without a commit, as stock
	// receive-pack does.
	noop bool
	// refusal is why access, a ref rule, the policy hook or the secret scan refused the
	// command (a git access reason, M5.E2), with refusalMsg the message it was refused with:
	// an atomic push's Result becomes msgAtomic, and these keep the cause.
	refusal, refusalMsg string
}

// refuse sets the command's result to msg, refused for reason.
func (c *command) refuse(reason, msg string) { c.Result, c.refusal, c.refusalMsg = msg, reason, msg }

func (c *command) isDelete() bool { return isZeroID(c.New) }

func (c *command) isCreate() bool { return isZeroID(c.Old) }

func isZeroID(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}

// pushRequest is the parsed head of a receive-pack request; Pack is the rest of the body.
type pushRequest struct {
	Commands []*command
	Caps     pktline.Capabilities
	Options  []string
	Pack     io.Reader
	// Via is "git" for receive-pack, "api" for a public API write (M5.W1), which also may
	// carry an idempotency key.
	Via            string
	IdempotencyKey string
	// PullRequest is the forge pull request an API write merges (M6.H1).
	PullRequest *transport.PullRequest
	// Import is FetchMirror's import_history: the provider's OP_IMPORT stands for every ref,
	// and the secret scan is the rescan's. OpenFor is how much longer than txn_ttl the
	// transaction may take, for a mirror fetch given a long timeout.
	Import  bool
	OpenFor time.Duration
}

var errProtocol = errors.New("protocol error")

// readPushRequest parses commands, capabilities and push options (M1.R3).
func readPushRequest(body io.Reader, objectFormat string) (*pushRequest, error) {
	pr := pktline.NewReader(body)
	req := &pushRequest{Pack: body}
	idLen := 40
	if objectFormat == "sha256" {
		idLen = 64
	}
	for first := true; ; first = false {
		line, kind, err := pr.ReadLine()
		if err != nil {
			return nil, fmt.Errorf("%w: reading commands: %w", errProtocol, err)
		}
		if kind == pktline.Flush {
			break
		}
		if first {
			line, req.Caps = pktline.SplitCapabilities(line)
		}
		if bytes.HasPrefix(line, []byte("shallow ")) {
			continue // a push from a shallow clone; nothing to do for it
		}
		f := strings.SplitN(string(line), " ", 3)
		if len(f) != 3 || len(f[0]) != idLen || len(f[1]) != idLen {
			return nil, fmt.Errorf("%w: bad command %q", errProtocol, line)
		}
		oldID, err1 := hex.DecodeString(f[0])
		newID, err2 := hex.DecodeString(f[1])
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("%w: bad object id in %q", errProtocol, line)
		}
		req.Commands = append(req.Commands, &command{Old: oldID, New: newID, Name: f[2]})
	}
	if len(req.Commands) == 0 {
		return req, nil
	}
	if req.Caps.Has("push-options") {
		for {
			line, kind, err := pr.ReadLine()
			if err != nil {
				return nil, fmt.Errorf("%w: reading push options: %w", errProtocol, err)
			}
			if kind == pktline.Flush {
				break
			}
			req.Options = append(req.Options, string(line))
		}
	}
	return req, nil
}

// writeReport writes report-status, inside side-band channel 1 when negotiated.
func writeReport(w *pktline.Writer, sideband bool, unpack string, cmds []*command) error {
	var buf bytes.Buffer
	rw := pktline.NewWriter(&buf)
	if unpack == "" {
		_ = rw.Line("unpack ok")
	} else {
		_ = rw.Line("unpack %s", unpack)
	}
	for _, c := range cmds {
		if c.Result == "" {
			_ = rw.Line("ok %s", c.Name)
		} else {
			_ = rw.Line("ng %s %s", c.Name, c.Result)
		}
	}
	_ = rw.Flush()
	if !sideband {
		return w.Raw(buf.Bytes())
	}
	if _, err := pktline.NewSideband(w, pktline.BandData).Write(buf.Bytes()); err != nil {
		return err
	}
	return w.Flush()
}

// checkRefName applies git check-ref-format's rules to a pushed ref (M1.R3): it must be under
// refs/, have no empty, dot-leading or .lock components, and none of the forbidden sequences.
func checkRefName(name string) error {
	if name == "HEAD" || !strings.HasPrefix(name, "refs/") {
		return errors.New("funny refname")
	}
	if strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") ||
		strings.Contains(name, "@{") || strings.Contains(name, "//") || name == "@" {
		return errors.New("funny refname")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return errors.New("funny refname")
		}
	}
	for comp := range strings.SplitSeq(name, "/") {
		if comp == "" || strings.HasPrefix(comp, ".") || strings.HasSuffix(comp, ".lock") {
			return errors.New("funny refname")
		}
	}
	return nil
}
