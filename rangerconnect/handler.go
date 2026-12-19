// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect

import (
	"bytes"
	"fmt"
	"mime"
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
	rangerContext bool
	legacy        http.Handler
	selector      EngineSelector
	observer      Observer
}

// WithHTTPOptions adds connecthttp options to both mounts: read limits,
// compression, interceptors' companions. On the ranger mount, the ranger
// codecs are applied after them and always win.
func WithHTTPOptions(options ...connecthttp.Option) Option {
	return func(c *handlerConfig) { c.httpOptions = append(c.httpOptions, options...) }
}

// WithoutConnectPaths serves the ranger paths only. Use it to put a service
// on Connect internally before anything is allowed to call it the new way.
func WithoutConnectPaths() Option {
	return func(c *handlerConfig) { c.connectPaths = false }
}

// WithoutRangerMetadata stops copying the request headers into ranger
// metadata (metadata.FromIncomingContext). Handlers that read headers
// through connect.CallInfoForServerContext no longer need it.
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
		short := full[strings.LastIndex(full, ".")+1:]
		if prev, ok := h.rangerNames[short]; ok && prev != full {
			return nil, fmt.Errorf("rangerconnect: services %s and %s share the ranger path /%s/", prev, full, short)
		}
		h.rangerNames[short] = full
	}

	connecthttp.Mount(h.connectMux, server, cfg.httpOptions...)

	rangerOptions := append([]connecthttp.Option{}, cfg.httpOptions...)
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
	connectMux *http.ServeMux
	rangerMux  *http.ServeMux
	cfg        handlerConfig
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	span := trace.SpanFromContext(r.Context())

	// Route first: which procedure, which protocol, which engine.
	var obs Observation
	service, method, ok := splitProcedure(r.URL.Path)
	if !ok {
		ranger.HttpError(span, w, r, status.Error(codes.NotFound, r.URL.Path+" is not available"))
		return
	}
	full, isRanger := h.rangerNames[service]
	_, isConnect := h.connectNames[service]
	switch {
	case isConnect && h.cfg.connectPaths && !(isRanger && isRangerRequest(r)):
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

	if h.cfg.rangerContext {
		ctx, cancel, err := ranger.AnnotateContext(r.Context(), r)
		if err != nil {
			ranger.HttpError(span, w, r, err)
			return
		}
		defer cancel()
		r = r.WithContext(ctx)
	}
	if obs.Protocol != ProtocolRanger {
		h.connectMux.ServeHTTP(w, r)
		return
	}
	h.serveRanger(w, r, span, full, method)
}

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
	if _, ok := rangerContentType(r.Header.Get("Content-Type")); !ok {
		return false
	}
	// ranger's server also reads application/grpc+proto, which is a gRPC
	// content type. gRPC clients must send "TE: trailers".
	return protocolOf(r) != ProtocolGRPC ||
		!strings.Contains(strings.ToLower(r.Header.Get("Te")), "trailers")
}

// serveRanger serves one ranger call through the Connect handler: the path
// and content type are mapped in, the error body is mapped out.
func (h *handler) serveRanger(w http.ResponseWriter, r *http.Request, span trace.Span, full, method string) {
	contentType, ok := rangerContentType(r.Header.Get("Content-Type"))
	if !ok {
		ranger.HttpError(span, w, r, status.Error(codes.InvalidArgument,
			fmt.Sprintf("unexpected content-type: %q", r.Header.Get("Content-Type"))))
		return
	}

	inner := r.Clone(r.Context())
	inner.URL.Path = "/" + full + "/" + method
	inner.URL.RawPath = ""
	inner.Header.Set("Content-Type", contentType)
	// ranger answers in the request's encoding; so does Connect. Error
	// bodies follow the same rule, through the normalized content type.
	inner.Header.Del("Accept")

	rw := &rangerResponseWriter{ResponseWriter: w}
	h.rangerMux.ServeHTTP(rw, inner)
	if rw.status == 0 || rw.status == http.StatusOK {
		return
	}

	// An error: re-encode it the way ranger's server does.
	p, ok := statusFromWireError(rw.body.Bytes())
	if !ok {
		// Connect's mux and handler answer some refusals with no body:
		// 404 for a method the service lacks, 405, 415.
		code := status.CodeFromHTTPStatus(rw.status)
		msg := http.StatusText(rw.status)
		if rw.status == http.StatusNotFound {
			code, msg = codes.NotFound, "method not defined"
		}
		p = &spb.Status{Code: int32(code), Message: msg}
	}
	hdr := w.Header()
	for _, k := range []string{"Content-Encoding", "Content-Length", "Accept-Post", "Allow"} {
		hdr.Del(k)
	}
	ranger.HttpError(span, w, inner, status.ErrorProto(p))
}

// rangerContentType maps the content types ranger's server accepts onto the
// ranger codecs' content types. ranger's generated server reads a body with
// no content type as JSON, and so does this.
func rangerContentType(ct string) (string, bool) {
	if ct == "" {
		return "application/json", true
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return "", false
	}
	switch mt {
	case ranger.ContentTypeProtobuf, ranger.ContentTypeOctetProtobuf, ranger.ContentTypeGrpcProtobuf:
		return "application/" + codecNameRangerProto, true
	case ranger.ContentTypeJson:
		return "application/json", true
	default:
		return "", false
	}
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

// rangerResponseWriter passes a successful response through and holds back
// an error response, so it can be rewritten in ranger's format.
type rangerResponseWriter struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *rangerResponseWriter) WriteHeader(code int) {
	if w.status != 0 {
		return
	}
	w.status = code
	if code == http.StatusOK {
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
