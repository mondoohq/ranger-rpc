// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect

import (
	"bytes"
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/status"
)

// Engine names the implementation that answers a call.
type Engine string

const (
	// EngineRanger is the services' ranger-rpc server (see WithLegacy).
	EngineRanger Engine = "ranger"
	// EngineConnect is the Connect handler.
	EngineConnect Engine = "connect"
)

// EngineSelector picks the engine for one ranger-path call. It runs on every
// such call, after the middleware in front of the handler (rangerguard's
// user is in the request's context), so it can decide per organization,
// per client or per call. It must be cheap and safe for concurrent use.
type EngineSelector func(*http.Request) Engine

// Fixed selects engine for every call.
func Fixed(engine Engine) EngineSelector {
	return func(*http.Request) Engine { return engine }
}

// Percentage selects EngineConnect for about percent() of the calls, 0 to
// 100, and EngineRanger for the rest. percent is read on every call, so a
// feature flag behind it takes effect at once.
func Percentage(percent func() int) EngineSelector {
	return func(*http.Request) Engine {
		if p := percent(); p >= 100 || (p > 0 && rand.IntN(100) < p) {
			return EngineConnect
		}
		return EngineRanger
	}
}

// Toggle is an engine switch that can be flipped at run time, from a
// feature-flag watcher or an admin endpoint. Its zero value selects
// EngineRanger.
type Toggle struct{ connect atomic.Bool }

// Set switches every following call to engine.
func (t *Toggle) Set(engine Engine) { t.connect.Store(engine == EngineConnect) }

// Engine returns the engine selected now.
func (t *Toggle) Engine() Engine {
	if t.connect.Load() {
		return EngineConnect
	}
	return EngineRanger
}

// Select is the Toggle's EngineSelector.
func (t *Toggle) Select(*http.Request) Engine { return t.Engine() }

// Protocol names the wire protocol a client used.
type Protocol string

const (
	ProtocolRanger  Protocol = "ranger"
	ProtocolConnect Protocol = "connect"
	ProtocolGRPC    Protocol = "grpc"
	ProtocolGRPCWeb Protocol = "grpcweb"
)

// UnknownMethod stands for the method in Observation.Procedure when the
// service has no such method.
const UnknownMethod = "unknown"

// Observation is one answered call, as the client received it.
type Observation struct {
	Engine   Engine
	Protocol Protocol
	// Procedure is the full procedure name, /<package>.<Service>/<Method>,
	// whichever path the client called. A method that is not registered is
	// reported as UnknownMethod, so the values are bounded.
	Procedure string
	// HTTPStatus is the response's HTTP status.
	HTTPStatus int
	// Code is the RPC status code the client read: from the error body for
	// ranger and Connect, from the last frame for Connect streams, from
	// grpc-status for gRPC and gRPC-Web. It is read the same way for both
	// engines, so their answers compare directly.
	//
	// It is Unknown when the response does not say: a stream that was cut
	// off, one whose last frame is compressed with anything but gzip, or a
	// WebSocket (HTTPStatus 101).
	Code     codes.Code
	Duration time.Duration
}

// Observer receives every Observation. It runs on the request's goroutine
// after the response is written; it must not block.
type Observer func(context.Context, Observation)

func protocolOf(r *http.Request) Protocol {
	ct := r.Header.Get("Content-Type")
	switch {
	case strings.HasPrefix(ct, "application/grpc-web"):
		return ProtocolGRPCWeb
	case strings.HasPrefix(ct, "application/grpc"):
		return ProtocolGRPC
	default:
		return ProtocolConnect
	}
}

// maxObservedErrorBody bounds the error body an observingWriter keeps to
// read the RPC code from. Error bodies are a status and a few details.
const maxObservedErrorBody = 64 << 10

// observingWriter passes the response through and keeps its status and what
// says how the call ended: the start of an error's body, or the last frame of
// an enveloped body.
type observingWriter struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
	frames *frameScanner
}

func (w *observingWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *observingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status == http.StatusOK {
		if w.frames == nil {
			w.frames = newFrameScanner(w.Header().Get("Content-Type"))
		}
		w.frames.scan(b)
	} else if w.body.Len() < maxObservedErrorBody {
		w.body.Write(b[:min(len(b), maxObservedErrorBody-w.body.Len())])
	}
	return w.ResponseWriter.Write(b)
}

func (w *observingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *observingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// result reads the HTTP status and RPC code the client received.
func (w *observingWriter) result(protocol Protocol) (int, codes.Code) {
	httpStatus := w.status
	if httpStatus == 0 {
		httpStatus = http.StatusOK
	}
	switch protocol {
	case ProtocolGRPC, ProtocolGRPCWeb:
		// gRPC answers 200 and puts the code in grpc-status: a header in a
		// trailers-only response, else a trailer. gRPC-Web sends its
		// trailers as the last frame of the body.
		hdr := w.Header()
		for _, k := range []string{"Grpc-Status", http.TrailerPrefix + "Grpc-Status"} {
			if v := hdr.Get(k); v != "" {
				if n, err := strconv.Atoi(v); err == nil {
					return httpStatus, codes.Code(n)
				}
			}
		}
		if httpStatus == http.StatusOK {
			return httpStatus, grpcWebTrailerCode(w.lastFrame("Grpc-Encoding"))
		}
		return httpStatus, status.CodeFromHTTPStatus(httpStatus)
	}
	if httpStatus == http.StatusOK {
		if strings.HasPrefix(w.Header().Get("Content-Type"), connectStreamPrefix) {
			return httpStatus, endStreamCode(w.lastFrame("Connect-Content-Encoding"))
		}
		return httpStatus, codes.OK
	}
	if protocol == ProtocolRanger {
		if p := parseRangerStatus(w.Header().Get("Content-Type"), w.body.Bytes()); p != nil {
			return httpStatus, codes.Code(p.GetCode())
		}
	} else if p, ok := statusFromWireError(w.body.Bytes()); ok {
		return httpStatus, codes.Code(p.GetCode())
	}
	return httpStatus, status.CodeFromHTTPStatus(httpStatus)
}

// lastFrame returns the frame that ends an enveloped body, or nil. The header
// named encodingHeader holds the frames' compression.
func (w *observingWriter) lastFrame(encodingHeader string) []byte {
	if w.frames == nil {
		return nil
	}
	return w.frames.last(w.Header().Get(encodingHeader))
}
