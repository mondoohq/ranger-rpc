// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect

import (
	"context"
	"fmt"
	"io"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"
)

// Connect picks a unary codec by the request's content type,
// application/<codec name>. Naming a binary codec "protobuf" makes a Connect
// handler accept ranger's application/protobuf as it is, and answer with the
// same content type, without rewriting a byte of the body.
const codecNameRangerProto = "protobuf"

// rangerProtoCodec is Connect's binary codec under ranger's name.
type rangerProtoCodec struct{ *connectproto.BinaryCodec }

func (rangerProtoCodec) Name() string { return codecNameRangerProto }

// rangerJSONCodec is Connect's JSON codec with ranger's JSON behavior: proto
// field names on output (big_number, not bigNumber), unknown fields
// discarded, and an empty body read as an empty message.
type rangerJSONCodec struct{ *connectproto.JSONCodec }

func newRangerJSONCodec() rangerJSONCodec {
	c := connectproto.NewJSONCodec()
	c.MarshalOptions.UseProtoNames = true
	c.UnmarshalOptions.DiscardUnknown = true
	return rangerJSONCodec{c}
}

func (c rangerJSONCodec) UnmarshalRead(_ context.Context, src io.Reader, msg any) error {
	m, ok := msg.(proto.Message)
	if !ok {
		return fmt.Errorf("%w: got %T", connectproto.ErrNotProtoMessage, msg)
	}
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	// ranger's generated server reads an empty JSON body as an empty
	// message; curl calls rely on it.
	if len(data) == 0 {
		return nil
	}
	return c.UnmarshalOptions.Unmarshal(data, m)
}

func rangerCodecs() []connect.Codec {
	return []connect.Codec{
		rangerProtoCodec{connectproto.NewBinaryCodec()},
		newRangerJSONCodec(),
	}
}
