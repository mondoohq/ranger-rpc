// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/status"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/types/known/anypb"
)

// grpcStatus is implemented by ranger's status errors.
type grpcStatus interface{ GRPCStatus() *status.Status }

// ToConnectError converts a ranger status error into a *connect.Error with
// the same code, message and details. A *connect.Error and any other error
// pass through unchanged; Connect sends the latter as Unknown.
//
// The codes convert by number: ranger and Connect both use gRPC's numbering.
func ToConnectError(err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	var gs grpcStatus
	if !errors.As(err, &gs) {
		return err
	}
	st := gs.GRPCStatus()
	if st == nil || st.Code() == codes.OK {
		return err
	}
	ce = connect.NewError(connect.Code(st.Code()), st.Message()).WithCause(err)
	for _, detail := range st.Proto().GetDetails() {
		d, derr := connectproto.NewErrorDetail(detail)
		if derr != nil {
			continue
		}
		ce = ce.WithDetail(d)
	}
	return ce
}

// FromConnectError converts a *connect.Error, wrapped or not, into a ranger
// status error with the same code, message and details, so code that checks
// status.Code(err) keeps working on a Connect client. Other errors pass
// through.
func FromConnectError(err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return err
	}
	p := &spb.Status{Code: int32(ce.Code()), Message: ce.Message()}
	for _, d := range ce.Details() {
		p.Details = append(p.Details, connectproto.ErrorDetailToAny(d))
	}
	return status.ErrorProto(p)
}

// StatusInterceptor converts the ranger status errors of the handler and of
// the interceptors that run inside it into Connect errors, so they reach every
// protocol with their code and details. Put it outermost; NewServer does.
// An error with a google.rpc.RetryInfo detail also sets the Retry-After
// header, as ranger's server does, for proxies and plain HTTP clients.
func StatusInterceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			err := ToConnectError(next(ctx, spec, stream))
			if secs, ok := retryAfterSeconds(err); ok {
				if info, ok := connect.CallInfoForServerContext(ctx); ok {
					info.ResponseHeader().Set("Retry-After", strconv.FormatInt(secs, 10))
				}
			}
			return err
		}
	}
}

// retryAfterSeconds returns the RetryInfo delay of a Connect error in whole
// seconds, rounded up, as ranger's server computes it.
func retryAfterSeconds(err error) (int64, bool) {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return 0, false
	}
	for _, d := range ce.Details() {
		m, derr := connectproto.UnmarshalErrorDetail(d)
		if derr != nil {
			continue
		}
		ri, ok := m.(*errdetails.RetryInfo)
		if !ok || ri.GetRetryDelay() == nil {
			continue
		}
		delay := ri.GetRetryDelay().AsDuration()
		if delay <= 0 {
			return 0, false
		}
		return int64((delay + time.Second - 1) / time.Second), true
	}
	return 0, false
}

// NewServer returns a connect.Server for handlers written against ranger:
// ranger status errors reach the client with their code, message and details,
// whether a handler or one of the interceptors returns them.
//
// The interceptors see a handler's error already converted, as a
// *connect.Error; StatusInterceptor runs around them all.
func NewServer(interceptors ...connect.ServerInterceptor) *connect.Server {
	chain := make([]connect.ServerInterceptor, 0, len(interceptors)+2)
	chain = append(chain, StatusInterceptor())
	chain = append(chain, interceptors...)
	chain = append(chain, convertErrors)
	return connect.NewServer(chain...)
}

// convertErrors is the part of StatusInterceptor that leaves the response
// headers alone: an interceptor further out may still replace the error.
func convertErrors(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		return ToConnectError(next(ctx, spec, stream))
	}
}

// The Connect protocol's unary error body.
// https://connectrpc.com/docs/protocol/#error-end-stream
type wireError struct {
	Code    string       `json:"code"`
	Message string       `json:"message,omitempty"`
	Details []wireDetail `json:"details,omitempty"`
}

type wireDetail struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

const typeURLPrefix = "type.googleapis.com/"

// statusFromWireError reads a Connect unary error body into a
// google.rpc.Status. ok is false when body is not a Connect error.
func statusFromWireError(body []byte) (*spb.Status, bool) {
	var we wireError
	if err := json.Unmarshal(body, &we); err != nil || we.Code == "" {
		return nil, false
	}
	var code connect.Code
	if err := code.UnmarshalText([]byte(we.Code)); err != nil {
		code = connect.CodeUnknown
	}
	p := &spb.Status{Code: int32(code), Message: we.Message}
	for _, d := range we.Details {
		value, err := decodeBase64(d.Value)
		if err != nil {
			continue
		}
		p.Details = append(p.Details, &anypb.Any{TypeUrl: typeURLPrefix + d.Type, Value: value})
	}
	return p, true
}

// wireErrorFromStatus is the inverse of statusFromWireError.
func wireErrorFromStatus(p *spb.Status) ([]byte, error) {
	code, err := connect.Code(p.GetCode()).MarshalText()
	if err != nil {
		return nil, err
	}
	we := wireError{Code: string(code), Message: p.GetMessage()}
	for _, d := range p.GetDetails() {
		url := d.GetTypeUrl()
		we.Details = append(we.Details, wireDetail{
			Type:  url[strings.LastIndex(url, "/")+1:],
			Value: base64.RawStdEncoding.EncodeToString(d.GetValue()),
		})
	}
	return json.Marshal(we)
}

// decodeBase64 accepts padded and unpadded standard base64, as the Connect
// protocol allows both.
func decodeBase64(s string) ([]byte, error) {
	if len(s)%4 != 0 {
		return base64.RawStdEncoding.DecodeString(s)
	}
	return base64.StdEncoding.DecodeString(s)
}
