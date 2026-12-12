package grpc

import (
	"encoding/binary"
	"errors"
	"fmt"

	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/hyperspike/gitdb/internal/transport"
)

// bulkCodec is the pass-through codec of the bulk plane (design §10.2). Bulk messages are
// ordinary protobuf (a header frame, then `bytes` data frames), so the wire format is plain
// proto. But a data frame is encoded here by writing a few bytes of tag and length in front of
// the caller's buffer, and decoded by slicing the received buffer, so a pack is never copied
// into a protobuf message. Every other message goes to the standard proto codec.
//
// It is installed only on the bulk listener and the bulk ClientConns.
type bulkCodec struct{ proto encoding.CodecV2 }

func newBulkCodec() bulkCodec { return bulkCodec{proto: encoding.GetCodecV2("proto")} }

// Name is "proto": the content type stays application/grpc+proto, because the bytes are.
func (bulkCodec) Name() string { return "proto" }

// MaxFrame is the largest data frame sent. gRPC's default receive limit is 4 MiB, and writes
// of any size, including chunks larger than bulk_chunk_size's default, are split to fit.
const MaxFrame = 1 << 20

type msgSender interface{ SendMsg(m any) error }

// sendBytes sends b as data frames of at most MaxFrame. Each frame is a copy, since io.Writer
// callers may reuse b once Write returns. It returns how many bytes were sent.
func sendBytes(s msgSender, field protowire.Number, b []byte) (int, error) {
	n := 0
	for len(b) > 0 {
		k := min(len(b), MaxFrame)
		if err := s.SendMsg(&outFrame{field: field, data: append([]byte(nil), b[:k]...)}); err != nil {
			return n, err
		}
		n, b = n+k, b[k:]
	}
	return n, nil
}

// outFrame is a data frame to send: field number field, wire type bytes, payload data.
type outFrame struct {
	field protowire.Number
	data  []byte
	chunk transport.Chunk // when set, data is chunk.Bytes() and the codec holds a reference
}

// inFrame receives either a header (into header) or a data frame (into data, backed by buf).
type inFrame struct {
	field  protowire.Number // the data field's number
	header proto.Message    // nil for streams whose only frames are data (responses)
	data   []byte
	isData bool
	buf    mem.Buffer // owns data; Free when done
}

func (f *inFrame) free() {
	if f.buf != nil {
		f.buf.Free()
		f.buf = nil
	}
	f.data = nil
}

// chunkReleaser is a mem.BufferPool whose Put releases a chunk: gRPC frees the buffer once the
// bytes have been written to the connection, and that drops the codec's reference.
type chunkReleaser struct{ c transport.Chunk }

func (r chunkReleaser) Get(n int) *[]byte { b := make([]byte, n); return &b }
func (r chunkReleaser) Put(*[]byte)       { r.c.Release() }

func (c bulkCodec) Marshal(v any) (mem.BufferSlice, error) {
	f, ok := v.(*outFrame)
	if !ok {
		return c.proto.Marshal(v)
	}
	hdr := protowire.AppendTag(make([]byte, 0, 1+binary.MaxVarintLen64), f.field, protowire.BytesType)
	hdr = protowire.AppendVarint(hdr, uint64(len(f.data)))
	out := mem.BufferSlice{mem.SliceBuffer(hdr)}
	switch {
	case f.chunk == nil:
		out = append(out, mem.SliceBuffer(f.data))
	case mem.IsBelowBufferPoolingThreshold(cap(f.data)):
		// gRPC wouldn't free a buffer this small, so the reference would never be released:
		// copy it instead.
		out = append(out, mem.SliceBuffer(append([]byte(nil), f.data...)))
		f.chunk.Release()
	default:
		d := f.data
		out = append(out, mem.NewBuffer(&d, chunkReleaser{f.chunk}))
	}
	return out, nil
}

func (c bulkCodec) Unmarshal(data mem.BufferSlice, v any) error {
	f, ok := v.(*inFrame)
	if !ok {
		return c.proto.Unmarshal(data, v)
	}
	buf := data.MaterializeToBuffer(mem.DefaultBufferPool())
	b := buf.ReadOnlyData()
	if num, typ, n := protowire.ConsumeTag(b); n > 0 && num == f.field && typ == protowire.BytesType {
		if payload, m := protowire.ConsumeBytes(b[n:]); m > 0 && n+m == len(b) {
			f.data, f.isData, f.buf = payload, true, buf
			return nil
		}
	}
	defer buf.Free()
	if len(b) == 0 { // an empty data frame encodes as zero bytes
		f.data, f.isData = nil, true
		return nil
	}
	if f.header == nil {
		return fmt.Errorf("bulk codec: unexpected frame (%d bytes)", len(b))
	}
	if err := proto.Unmarshal(b, f.header); err != nil {
		return err
	}
	f.isData = false
	return nil
}

var errHeaderExpected = errors.New("bulk stream: the first frame must be a header")
