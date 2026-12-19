// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"io"
	"strconv"
	"strings"

	"go.mondoo.com/ranger-rpc/codes"
)

// Connect streams and gRPC-Web answer HTTP 200 and say how the call ended in
// the last frame of the body. A frame is a flags byte, a big-endian uint32
// length and the payload.
const (
	frameHeaderSize = 5

	frameCompressed       = 0b00000001
	frameConnectEndStream = 0b00000010
	frameGRPCWebTrailer   = 0b10000000

	connectStreamPrefix = "application/connect+"
	grpcWebPrefix       = "application/grpc-web"

	// maxObservedFrame bounds what the last frame may decompress to.
	maxObservedFrame = 1 << 20
)

// frameScanner follows the frames of a body as it is written and keeps the
// one that ends it. Messages are skipped, not buffered.
type frameScanner struct {
	lastFlag byte // the flag of the ending frame; 0 if the body has no frames

	header    [frameHeaderSize]byte
	headerLen int
	remaining uint32 // payload bytes of the current frame still to come

	ending     bool // the current frame is the ending one
	compressed bool
	payload    bytes.Buffer
}

// newFrameScanner returns a scanner for a body of the given content type. It
// ignores a body that has no frames to look for.
func newFrameScanner(contentType string) *frameScanner {
	switch {
	case strings.HasPrefix(contentType, connectStreamPrefix):
		return &frameScanner{lastFlag: frameConnectEndStream}
	case strings.HasPrefix(contentType, grpcWebPrefix):
		return &frameScanner{lastFlag: frameGRPCWebTrailer}
	default:
		return &frameScanner{}
	}
}

// scan reads the next part of the body. Frames may be split anywhere.
func (s *frameScanner) scan(b []byte) {
	if s.lastFlag == 0 {
		return
	}
	for len(b) > 0 {
		if s.remaining == 0 {
			n := copy(s.header[s.headerLen:], b)
			s.headerLen += n
			b = b[n:]
			if s.headerLen < frameHeaderSize {
				return
			}
			s.headerLen = 0
			s.remaining = binary.BigEndian.Uint32(s.header[1:])
			s.ending = s.header[0]&s.lastFlag != 0
			if s.ending {
				s.compressed = s.header[0]&frameCompressed != 0
				s.payload.Reset()
			}
			continue
		}
		n := len(b)
		if uint64(n) > uint64(s.remaining) {
			n = int(s.remaining)
		}
		if s.ending {
			if room := maxObservedErrorBody - s.payload.Len(); room > 0 {
				s.payload.Write(b[:min(n, room)])
			}
		}
		s.remaining -= uint32(n)
		b = b[n:]
	}
}

// last returns the payload of the ending frame, or nil if there was none or
// it cannot be read.
func (s *frameScanner) last(encoding string) []byte {
	if !s.compressed {
		return s.payload.Bytes()
	}
	if encoding != "gzip" {
		return nil
	}
	zr, err := gzip.NewReader(&s.payload)
	if err != nil {
		return nil
	}
	// A payload cut off at the limit still yields its start, and gRPC-Web's
	// status comes first.
	b, _ := io.ReadAll(io.LimitReader(zr, maxObservedFrame))
	return b
}

// endStreamCode reads the code from a Connect end-of-stream message.
// https://connectrpc.com/docs/protocol/#error-end-stream
func endStreamCode(frame []byte) codes.Code {
	var end struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(frame, &end); err != nil {
		return codes.Unknown
	}
	if len(end.Error) == 0 || string(end.Error) == "null" {
		return codes.OK
	}
	p, ok := statusFromWireError(end.Error)
	if !ok {
		return codes.Unknown
	}
	return codes.Code(p.GetCode())
}

// grpcWebTrailerCode reads grpc-status from a gRPC-Web trailer frame, an
// HTTP/1 header block.
func grpcWebTrailerCode(frame []byte) codes.Code {
	for line := range strings.Lines(string(frame)) {
		k, v, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "grpc-status") {
			continue
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 32); err == nil {
			return codes.Code(n)
		}
	}
	return codes.Unknown
}
