// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect

import (
	"context"
	"fmt"
	"io"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"go.mondoo.com/ranger-rpc"
	"google.golang.org/protobuf/proto"
)

// rangerCodec reads and writes messages as ranger's server does.
//
// Connect picks a unary codec by the request's content type,
// application/<codec name>, and uses it both ways. ranger picks the request's
// encoding by Content-Type and the response's by Accept, so there is a codec
// for each combination; the bridge selects one by rewriting the content type.
type rangerCodec struct {
	protoIn, protoOut bool
}

// rangerCodecFor returns the codec for a ranger request's headers.
func rangerCodecFor(contentType, accept string) rangerCodec {
	if accept == "" {
		accept = contentType
	}
	return rangerCodec{protoIn: isRangerProto(contentType), protoOut: isRangerProto(accept)}
}

func (c rangerCodec) Name() string {
	switch {
	case c.protoIn && c.protoOut:
		return "protobuf"
	case c.protoIn:
		return "protobuf-to-json"
	case c.protoOut:
		return "json-to-protobuf"
	default:
		return "json"
	}
}

func (c rangerCodec) responseContentType() string {
	if c.protoOut {
		return ranger.ContentTypeProtobuf
	}
	return ranger.ContentTypeJson
}

// vtprotoMessage is implemented by messages with vtprotobuf code. ranger's
// server writes responses with it. Besides being faster, it does not refuse a
// string that is not valid UTF-8, which proto.Marshal does.
type vtprotoMessage interface{ MarshalVT() ([]byte, error) }

func (c rangerCodec) MarshalWrite(ctx context.Context, dst io.Writer, msg any) error {
	if !c.protoOut {
		return rangerJSON.MarshalWrite(ctx, dst, msg)
	}
	if m, ok := msg.(vtprotoMessage); ok {
		data, err := m.MarshalVT()
		if err != nil {
			return err
		}
		_, err = dst.Write(data)
		return err
	}
	return rangerProto.MarshalWrite(ctx, dst, msg)
}

func (c rangerCodec) UnmarshalRead(_ context.Context, src io.Reader, msg any) error {
	m, ok := msg.(proto.Message)
	if !ok {
		return fmt.Errorf("%w: got %T", connectproto.ErrNotProtoMessage, msg)
	}
	data, err := readAll(src)
	if err != nil {
		return err
	}
	if c.protoIn {
		return rangerProto.UnmarshalOptions.Unmarshal(data, m)
	}
	// ranger's generated server reads an empty JSON body as an empty
	// message; curl calls rely on it.
	if len(data) == 0 {
		return nil
	}
	return rangerJSON.UnmarshalOptions.Unmarshal(data, m)
}

// readAll returns the message. Connect hands a codec the whole message in a
// buffer; reading it from there, without a copy, keeps a large message from
// taking twice its size in memory. Both unmarshalers copy what they keep.
func readAll(src io.Reader) ([]byte, error) {
	if b, ok := src.(interface{ Bytes() []byte }); ok {
		return b.Bytes(), nil
	}
	return io.ReadAll(src)
}

var (
	rangerProto = connectproto.NewBinaryCodec()
	rangerJSON  = newRangerJSON()
)

// newRangerJSON returns Connect's JSON codec with ranger's options: proto
// field names on output (big_number, not bigNumber) and unknown fields
// discarded.
func newRangerJSON() *connectproto.JSONCodec {
	c := connectproto.NewJSONCodec()
	c.MarshalOptions.UseProtoNames = true
	c.UnmarshalOptions.DiscardUnknown = true
	return c
}

func rangerCodecs() []connect.Codec {
	return []connect.Codec{
		rangerCodec{protoIn: true, protoOut: true},
		rangerCodec{protoIn: true, protoOut: false},
		rangerCodec{protoIn: false, protoOut: true},
		rangerCodec{protoIn: false, protoOut: false},
	}
}
