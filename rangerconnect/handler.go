// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"go.mondoo.com/ranger-rpc"
	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/status"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	spb "google.golang.org/genproto/googleapis/rpc/status"
)

// Option configures NewHandler.
type Option func(*handlerConfig)

type handlerConfig struct {
	httpOptions   []connecthttp.Option
	connectPaths  bool
	connectGET    bool
	rangerContext bool
	legacy        http.Handler
	selector      EngineSelector
	observer      Observer
}

// WithHTTPOptions adds connecthttp options to both mounts: read limits,
// compression. On the ranger mount, the ranger codecs are applied after them
// and always win, and responses are never compressed, as ranger's were not.
//
// The Connect paths refuse messages over 4 MiB unless connecthttp's
// WithReadMaxBytes says otherwise. The ranger paths have no limit, as ranger
// has none, until WithReadMaxBytes sets one, which then applies to both.
func WithHTTPOptions(options ...connecthttp.Option) Option {
	return func(c *handlerConfig) { c.httpOptions = append(c.httpOptions, options...) }
}

// WithoutConnectPaths serves the ranger paths only. Use it to put a service
// on Connect internally before anything is allowed to call it the new way.
func WithoutConnectPaths() Option {
	return func(c *handlerConfig) { c.connectPaths = false }
}

// WithConnectGET lets Connect clients call methods marked
// idempotency_level = NO_SIDE_EFFECTS with HTTP GET, as connecthttp.Mount
// does. Without it, the Connect paths answer GET with 405, as ranger paths
// only take a message in the body.
//
// Only use it where authentication does not depend on the body. A GET
// carries its message in the URL, not the body, so rangerguard's certificate
// authenticator, which signs the body, would accept any message there with a
// token signed for an empty body.
func WithConnectGET() Option {
	return func(c *handlerConfig) { c.connectGET = true }
}

// WithoutRangerMetadata stops copying the request headers into ranger
// metadata (metadata.FromIncomingContext). Handlers that read headers
// through connect.CallInfoForServerContext no longer need it. A ranger
// call's Request-Timeout still sets the handler's deadline.
func WithoutRangerMetadata() Option {
	return func(c *handlerConfig) { c.rangerContext = false }
}

// WithLegacy keeps the services' ranger-rpc server behind the handler and
// lets selector pick, call by call, which engine answers a ranger-path call:
// EngineRanger sends it to legacy unchanged, EngineConnect through the
// Connect handler. Calls on the Connect paths always use Connect: the
// ranger server cannot answer them.
//
// legacy is what served these paths before: a generated NewXServer(impl),
// or a mux of several, which sees the request exactly as it arrived. A nil
// selector selects EngineRanger for every call, so a deploy changes nothing
// until the selector says so.
//
// This is how a server rolls the Connect engine out behind a feature flag
// and rolls it back without a deploy; WithObserver shows what each engine
// answers.
func WithLegacy(legacy http.Handler, selector EngineSelector) Option {
	return func(c *handlerConfig) {
		c.legacy = legacy
		c.selector = selector
	}
}

// WithObserver calls observer once for every call to a known service, after it
// is answered, with the engine that served it and what the client received. See NewOtelObserver for metrics.
func WithObserver(observer Observer) Option {
	return func(c *handlerConfig) { c.observer = observer }
}

// NewHandler returns one http.Handler that serves the services registered on
// server to both kinds of client:
//
//   - Connect, gRPC and gRPC-Web at the Connect paths, /<package>.<Service>/<Method>;
//   - ranger-rpc at the ranger paths, /<Service>/<Method>, with ranger's
//     content types, JSON field names, error bodies, HTTP status codes and
//     Retry-After header.
//
// Mount it where the ranger handlers of those services were mounted, behind
// the same middleware (rangerguard, CORS, http.StripPrefix): to those, a
// ranger call looks exactly as it did.
//
// A ranger call is answered as ranger's server answers it, whatever the caller
// sends; the exception is a body that does not parse, which is the caller's
// error (InvalidArgument) here and was the server's (Unknown) there.
//
// By default every request's headers are put into the context as ranger
// metadata, as ranger's own server does, so handler code that reads
// metadata.FromIncomingContext works on both protocols.
//
// A service whose proto file declares no package has one path for both kinds
// of client. There the request decides: ranger's content types select ranger,
// and JSON, which both use, is ranger's unless the Connect-Protocol-Version
// header is set, as Connect's generated clients do.
//
// Two services of server that share a bare name cannot both have a ranger
// path; NewHandler returns an error, and they need handlers of their own,
// mounted under different prefixes, as their ranger servers were.
func NewHandler(server *connect.Server, opts ...Option) (http.Handler, error) {
	cfg := handlerConfig{connectPaths: true, rangerContext: true}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.legacy != nil && cfg.selector == nil {
		cfg.selector = Fixed(EngineRanger)
	}

	h := &handler{
		rangerNames:  map[string]string{},
		connectNames: map[string]struct{}{},
		procedures:   map[string]struct{}{},
		unary:        map[string]struct{}{},
		connectMux:   http.NewServeMux(),
		rangerMux:    http.NewServeMux(),
		cfg:          cfg,
	}
	for spec := range server.Specs() {
		full, _, ok := splitProcedure(spec.Procedure)
		if !ok {
			continue
		}
		h.connectNames[full] = struct{}{}
		h.procedures[spec.Procedure] = struct{}{}
		if spec.StreamType != connect.StreamTypeUnary {
			// ranger has no streaming; the method stays Connect-only.
			continue
		}
		h.unary[spec.Procedure] = struct{}{}
		short := full[strings.LastIndex(full, ".")+1:]
		if prev, ok := h.rangerNames[short]; ok && prev != full {
			return nil, fmt.Errorf("rangerconnect: services %s and %s share the ranger path /%s/", prev, full, short)
		}
		h.rangerNames[short] = full
	}

	connecthttp.Mount(h.connectMux, server, cfg.httpOptions...)

	// ranger has no size limit, and clients in the field may rely on that.
	// An explicit limit in cfg.httpOptions still applies.
	rangerOptions := append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, cfg.httpOptions...)
	rangerOptions = append(rangerOptions, connecthttp.WithCodecs(rangerCodecs()...))
	connecthttp.Mount(h.rangerMux, server, rangerOptions...)
	return h, nil
}

type handler struct {
	// rangerNames maps a service's bare name to its full name.
	rangerNames  map[string]string
	connectNames map[string]struct{}
	// procedures holds the registered procedures, /<full name>/<method>.
	procedures map[string]struct{}
	// unary holds the unary ones: the only ones on the ranger paths.
	unary      map[string]struct{}
	connectMux *http.ServeMux
	rangerMux  *http.ServeMux
	cfg        handlerConfig
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	span := trace.SpanFromContext(r.Context())

	// Route first: which procedure, which protocol, which engine.
	var obs Observation
	// method is empty for a path that has no method or one that is not a
	// method name, such as /Scan/ or /Scan/Run/x. On a ranger path, ranger
	// answers it, like a method it lacks, with "method not defined".
	service, method := splitPath(r.URL.Path)
	full, isRanger := h.rangerNames[service]
	_, isConnect := h.connectNames[service]
	switch {
	// On a path both protocols share, a request that looks like ranger's is.
	case isConnect && h.cfg.connectPaths && !(isRanger && isRangerRequest(r)):
		if method == "" {
			ranger.HttpError(span, w, r, status.Error(codes.NotFound, r.URL.Path+" is not available"))
			return
		}
		obs = Observation{Engine: EngineConnect, Protocol: protocolOf(r), Procedure: h.procedureLabel(service, method)}
	case isRanger:
		engine := EngineConnect
		if h.cfg.legacy != nil {
			engine = h.cfg.selector(r)
		}
		obs = Observation{Engine: engine, Protocol: ProtocolRanger, Procedure: h.procedureLabel(full, method)}
	default:
		ranger.HttpError(span, w, r, status.Error(codes.NotFound, r.URL.Path+" is not available"))
		return
	}
	span.SetAttributes(attribute.String("mondoo.ranger.engine", string(obs.Engine)),
		attribute.String("mondoo.ranger.protocol", string(obs.Protocol)))

	if h.cfg.observer != nil {
		start := time.Now()
		ow := &observingWriter{ResponseWriter: w}
		w = ow
		defer func() {
			obs.Duration = time.Since(start)
			obs.HTTPStatus, obs.Code = ow.result(obs.Protocol)
			h.cfg.observer(r.Context(), obs)
		}()
	}

	if obs.Engine == EngineRanger {
		// The legacy server reads the request as it always has, metadata
		// and timeout included.
		h.cfg.legacy.ServeHTTP(w, r)
		return
	}

	if obs.Protocol != ProtocolRanger {
		if r.Method == http.MethodGet && !h.cfg.connectGET {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if h.cfg.rangerContext {
			ctx, cancel := connectMetadata(r)
			defer cancel()
			r = r.WithContext(ctx)
		}
		h.connectMux.ServeHTTP(w, r)
		return
	}
	h.serveRanger(w, r, span, full, method)
}

// connectMetadata returns r's context with its headers as ranger metadata,
// for a call on a Connect path. ranger's Request-Timeout is left out of it:
// Connect clients set deadlines their own way, and an error for a bad value
// would be in ranger's format, which they cannot read.
func connectMetadata(r *http.Request) (context.Context, context.CancelFunc) {
	if r.Header.Get(requestTimeoutHeader) != "" {
		rr := *r
		rr.Header = r.Header.Clone()
		rr.Header.Del(requestTimeoutHeader)
		r = &rr
	}
	ctx, cancel, err := ranger.AnnotateContext(r.Context(), r)
	if err != nil {
		// Only Request-Timeout can fail, and it is not there.
		return r.Context(), func() {}
	}
	return ctx, cancel
}

// rangerContext returns the context for a ranger call, as ranger's server
// prepares it: the deadline of Request-Timeout and, unless
// WithoutRangerMetadata, the headers as ranger metadata.
func (h *handler) rangerContext(r *http.Request) (context.Context, context.CancelFunc, error) {
	ctx, cancel, err := ranger.AnnotateContext(r.Context(), r)
	if err != nil || h.cfg.rangerContext {
		return ctx, cancel, err
	}
	deadline, ok := ctx.Deadline()
	cancel()
	if !ok {
		return r.Context(), func() {}, nil
	}
	ctx, cancel = context.WithDeadline(r.Context(), deadline)
	return ctx, cancel, nil
}

const requestTimeoutHeader = "Request-Timeout"

// procedureLabel names a procedure for the observer. The method comes from
// the URL, so one that is not registered is reported as UnknownMethod: a
// client must not be able to create metric series.
func (h *handler) procedureLabel(full, method string) string {
	procedure := "/" + full + "/" + method
	if _, ok := h.procedures[procedure]; !ok {
		return "/" + full + "/" + UnknownMethod
	}
	return procedure
}

// isRangerRequest tells a ranger call from a Connect, gRPC or gRPC-Web call
// on a path that serves both.
func isRangerRequest(r *http.Request) bool {
	if r.Header.Get("Connect-Protocol-Version") != "" || r.Header.Get("Upgrade") != "" {
		return false
	}
	if r.Method == http.MethodGet && r.URL.Query().Has("encoding") {
		// A Connect GET carries its codec and message in the query.
		return false
	}
	if !isRangerContentType(r.Header.Get("Content-Type")) {
		return false
	}
	// ranger's server also reads application/grpc+proto, which is a gRPC
	// content type. gRPC clients must send "TE: trailers".
	return protocolOf(r) != ProtocolGRPC ||
		!strings.Contains(strings.ToLower(r.Header.Get("Te")), "trailers")
}

// rangerCallKey marks the context of a call on a ranger path. Its value is
// the call's *rangerCall.
type rangerCallKey struct{}

// rangerCall is what the bridge and the interceptors share of a ranger call.
type rangerCall struct {
	// header is the request's headers as the client sent them. The bridge
	// rewrites some for Connect; restoreRangerHeader puts them back.
	header   http.Header
	restored bool

	// status is the error the call ends with, as the handler returned it,
	// and err what StatusInterceptor made of it; nil if the error came from
	// elsewhere.
	status *spb.Status
	err    *connect.Error
}

func rangerCallFrom(ctx context.Context) *rangerCall {
	call, _ := ctx.Value(rangerCallKey{}).(*rangerCall)
	return call
}

func isRangerCall(ctx context.Context) bool { return rangerCallFrom(ctx) != nil }

// restoreRangerHeader gives the handler and the interceptors of a ranger
// call the headers the client sent, in connect.CallInfo: Content-Type and
// Accept as they were, and none that the bridge added for Connect.
func restoreRangerHeader(ctx context.Context) {
	call := rangerCallFrom(ctx)
	if call == nil || call.restored {
		return
	}
	call.restored = true
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return
	}
	hdr := info.RequestHeader()
	for k := range hdr.All() {
		hdr.Delete(k)
	}
	for k, vs := range call.header {
		for _, v := range vs {
			hdr.Add(k, v)
		}
	}
}

// serveRanger serves one ranger call through the Connect handler: the path
// and content type are mapped in, the content type and error body are mapped
// out. r itself is left alone; HttpError reads ranger's own headers from it.
func (h *handler) serveRanger(w http.ResponseWriter, r *http.Request, span trace.Span, full, method string) {
	contentType := r.Header.Get("Content-Type")
	if !isRangerContentType(contentType) {
		ranger.HttpError(span, w, r, status.Error(codes.InvalidArgument,
			fmt.Sprintf("unexpected content-type: %q", contentType)))
		return
	}
	procedure := "/" + full + "/" + method
	if _, ok := h.unary[procedure]; !ok {
		// Connect would answer Unimplemented, or for a streaming method,
		// Unsupported Media Type. Clients that fall back when a server lacks
		// a method look for ranger's NotFound.
		ranger.HttpError(span, w, r, status.Error(codes.NotFound, "method not defined"))
		return
	}
	// Checked after the content type and the method, as ranger does.
	ctx, cancel, err := h.rangerContext(r)
	if err != nil {
		ranger.HttpError(span, w, r, err)
		return
	}
	defer cancel()

	codec := rangerCodecFor(contentType, r.Header.Get("Accept"))
	call := &rangerCall{header: r.Header}
	inner := r.Clone(context.WithValue(ctx, rangerCallKey{}, call))
	body := &readErrorRecorder{ReadCloser: inner.Body}
	inner.Body = body
	// ranger does not look at the HTTP method; Connect accepts POST only.
	inner.Method = http.MethodPost
	inner.URL.Path = procedure
	inner.URL.RawPath = ""
	inner.Header.Set("Content-Type", "application/"+codec.Name())
	// These mean nothing to ranger, so a caller may send anything in them.
	// The handler still sees them in ranger's metadata.
	for _, k := range []string{"Accept", "Accept-Encoding", "Content-Encoding", "Connect-Timeout-Ms"} {
		inner.Header.Del(k)
	}
	// Satisfies connecthttp.WithRequireConnectProtocolHeader.
	inner.Header.Set("Connect-Protocol-Version", "1")

	rw := &rangerResponseWriter{ResponseWriter: w, contentType: codec.responseContentType()}
	h.rangerMux.ServeHTTP(rw, inner)
	if rw.status == 0 {
		// An empty message: nothing was written, so set the headers now.
		rw.WriteHeader(http.StatusOK)
	}
	if rw.status == http.StatusOK {
		return
	}

	// An error: re-encode it the way ranger's server does.
	p := call.status
	switch {
	case body.err != nil:
		// ranger's answer to any body it could not read, such as one over
		// the limit of an http.MaxBytesHandler in front.
		p = &spb.Status{Code: int32(codes.DataLoss), Message: "unrecoverable data loss or corruption"}
	case p == nil:
		var ok bool
		if p, ok = statusFromWireError(rw.body.Bytes()); !ok {
			p = &spb.Status{Code: int32(status.CodeFromHTTPStatus(rw.status)), Message: http.StatusText(rw.status)}
		}
	}
	hdr := w.Header()
	for _, k := range []string{"Accept-Encoding", "Content-Encoding", "Content-Length", "Accept-Post", "Allow"} {
		hdr.Del(k)
	}
	ranger.HttpError(span, w, r, status.ErrorProto(p))
}

// isRangerContentType reports whether ranger's server accepts a request with
// this content type. It ignores case and parameters, and accepts none at all.
func isRangerContentType(contentType string) bool {
	if contentType == "" {
		return true
	}
	mt, _, _ := strings.Cut(contentType, ";")
	mt = strings.TrimSpace(strings.ToLower(mt))
	return mt == ranger.ContentTypeJson || isRangerProto(mt)
}

// isRangerProto reports whether ranger's server reads or writes protobuf for
// this exact Content-Type or Accept value; for any other, it is JSON. That
// includes "application/protobuf; charset=utf-8": ranger accepts the request
// (see isRangerContentType) and then reads and answers JSON. Do not normalize
// the value here, or callers would get another encoding than they do today.
func isRangerProto(value string) bool {
	switch value {
	case ranger.ContentTypeProtobuf, ranger.ContentTypeOctetProtobuf, ranger.ContentTypeGrpcProtobuf:
		return true
	}
	return false
}

// splitPath splits /<service>/<method>. method is empty if the rest of the
// path is not a method name; service is empty if there is no method part.
func splitPath(path string) (service, method string) {
	path = strings.TrimPrefix(path, "/")
	service, method, ok := strings.Cut(path, "/")
	if !ok {
		return "", ""
	}
	if strings.Contains(method, "/") {
		method = ""
	}
	return service, method
}

// splitProcedure splits /<service>/<method>.
func splitProcedure(path string) (service, method string, ok bool) {
	path = strings.TrimPrefix(path, "/")
	service, method, ok = strings.Cut(path, "/")
	if !ok || service == "" || method == "" || strings.Contains(method, "/") {
		return "", "", false
	}
	return service, method, true
}

// readErrorRecorder keeps the first error, other than io.EOF, of reading a
// request body.
type readErrorRecorder struct {
	io.ReadCloser
	err error
}

func (r *readErrorRecorder) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}

// rangerResponseWriter passes a successful response through under
// contentType, and holds back an error response, so it can be rewritten in
// ranger's format.
type rangerResponseWriter struct {
	http.ResponseWriter
	contentType string
	status      int
	body        bytes.Buffer
}

func (w *rangerResponseWriter) WriteHeader(code int) {
	if w.status != 0 {
		return
	}
	w.status = code
	if code == http.StatusOK {
		w.Header().Set("Content-Type", w.contentType)
		w.Header().Del("Accept-Encoding")
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *rangerResponseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.status != http.StatusOK {
		return w.body.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

func (w *rangerResponseWriter) Flush() {
	if w.status != http.StatusOK {
		return
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *rangerResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
