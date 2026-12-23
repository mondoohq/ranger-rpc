// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package compat_test

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"go.mondoo.com/ranger-rpc"
	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/compat/compatpb"
	"go.mondoo.com/ranger-rpc/plugins/authentication/cert"
	"go.mondoo.com/ranger-rpc/plugins/authentication/statictoken"
	"go.mondoo.com/ranger-rpc/plugins/rangerguard/crypto"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/google/go-cmp/cmp"
)

var update = flag.Bool("update", false, "rewrite MATRIX.md from this run")

const matrixFile = "MATRIX.md"

type outcome int

const (
	pass outcome = iota
	fail
	notApplicable
)

type result struct {
	outcome outcome
	note    string
}

func ok() result            { return result{outcome: pass} }
func na(note string) result { return result{outcome: notApplicable, note: note} }
func failf(format string, a ...any) result {
	return result{outcome: fail, note: fmt.Sprintf(format, a...)}
}
func failErr(what string, err error) result { return failf("%s: %s", what, inspectError(err)) }
func (r result) is(o outcome) bool          { return r.outcome == o }
func passIf(cond bool, format string, a ...any) result {
	if cond {
		return ok()
	}
	return failf(format, a...)
}

// scenarioEnv is what a scenario gets: the client under test, and the
// recorder under it.
type scenarioEnv struct {
	client caller
	http   *recorder
	kind   clientKind
}

type scenario struct {
	id   string
	desc string
	// guard puts rangerguard with the certificate authenticator in front.
	guard bool
	// plugins are the ranger client plugins the client runs.
	plugins func(t *testing.T) []ranger.ClientPlugin
	run     func(ctx context.Context, env scenarioEnv) result
}

const probeHeader = "X-Compat-Probe"

func richRequest() *compatpb.EchoRequest {
	return &compatpb.EchoRequest{
		Text:      "héllo ✓",
		BigNumber: 1<<62 + 7,
		Blob:      []byte{0, 1, 2, 0xff},
		Tags:      []string{"a", "b"},
		Children:  map[string]*compatpb.Inner{"x": {Name: "x", Value: -1}},
		Inner:     &compatpb.Inner{Name: "inner", Value: 42},
		Choice:    &compatpb.EchoRequest_ChoiceNumber{ChoiceNumber: 7},
		Maybe:     proto.String(""),
		Color:     compatpb.Color_COLOR_GREEN,
		CreatedAt: timestamppb.New(time.Date(2026, 12, 19, 10, 0, 0, 123, time.UTC)),
	}
}

// allCodes are the non-OK codes a handler can return.
var allCodes = func() []codes.Code {
	var cs []codes.Code
	for c := codes.Canceled; c <= codes.Unauthenticated; c++ {
		cs = append(cs, c)
	}
	return cs
}()

var scenarios = []scenario{
	{
		id:   "roundtrip",
		desc: "a request with every field shape (int64, bytes, map, oneof, optional, enum, Timestamp) comes back unchanged",
		run: func(ctx context.Context, env scenarioEnv) result {
			req := richRequest()
			resp, err := env.client.Echo(ctx, req)
			if err != nil {
				return failErr("call", err)
			}
			if diff := cmp.Diff(req, resp.GetEcho(), protocmp.Transform()); diff != "" {
				return failf("echo differs")
			}
			return ok()
		},
	},
	{
		id:   "empty-message",
		desc: "an empty request message (a zero-byte protobuf body) is accepted",
		run: func(ctx context.Context, env scenarioEnv) result {
			if _, err := env.client.Nothing(ctx, &compatpb.Empty{}); err != nil {
				return failErr("call", err)
			}
			return ok()
		},
	},
	{
		id:   "unknown-fields",
		desc: "a request with a field the server's schema lacks (newer client, older server) is accepted",
		run: func(ctx context.Context, env scenarioEnv) result {
			req := &compatpb.EchoRequest{Text: "x"}
			req.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1))
			if _, err := env.client.Echo(ctx, req); err != nil {
				return failErr("call", err)
			}
			return ok()
		},
	},
	{
		id:   "error-codes",
		desc: "each of the 16 non-OK status codes reaches the client as the same code",
		run: func(ctx context.Context, env scenarioEnv) result {
			var wrong []string
			for _, c := range allCodes {
				_, err := env.client.Fail(ctx, &compatpb.FailRequest{Code: int32(c), Message: "boom"})
				if got := inspectError(err).code; err == nil || got != c {
					wrong = append(wrong, fmt.Sprintf("%s→%s", c, got))
				}
			}
			if len(wrong) == 0 {
				return ok()
			}
			note := strings.Join(wrong[:min(3, len(wrong))], ", ")
			if len(wrong) > 3 {
				note += ", …"
			}
			return failf("%d/16 wrong: %s", len(wrong), note)
		},
	},
	{
		id:   "error-message",
		desc: "the error message reaches the client unchanged",
		run: func(ctx context.Context, env scenarioEnv) result {
			const msg = "asset //x not found: ünïcode"
			_, err := env.client.Fail(ctx, &compatpb.FailRequest{Code: int32(codes.NotFound), Message: msg})
			got := inspectError(err)
			return passIf(err != nil && got.message == msg, "got %q", truncate(got.message, 40))
		},
	},
	{
		id:   "error-details",
		desc: "a google.rpc.RetryInfo error detail reaches the client",
		run: func(ctx context.Context, env scenarioEnv) result {
			_, err := env.client.Fail(ctx, &compatpb.FailRequest{Code: int32(codes.ResourceExhausted), Message: "slow down", RetryAfterMs: 1500})
			got := inspectError(err)
			return passIf(got.retry != nil && got.retry.GetRetryDelay().AsDuration() == 1500*time.Millisecond, "no RetryInfo (%s)", got)
		},
	},
	{
		id:   "retry-after",
		desc: "an error with RetryInfo carries an HTTP Retry-After header (for proxies and plain HTTP clients)",
		run: func(ctx context.Context, env scenarioEnv) result {
			_, _ = env.client.Fail(ctx, &compatpb.FailRequest{Code: int32(codes.Unavailable), Message: "later", RetryAfterMs: 1500})
			hdr, _ := env.http.last()
			return passIf(hdr.Get("Retry-After") == "2", "no Retry-After header")
		},
	},
	{
		id:   "metadata",
		desc: "request headers reach the handler as ranger metadata (metadata.FromIncomingContext)",
		run: func(ctx context.Context, env scenarioEnv) result {
			resp, err := env.client.Echo(ctx, &compatpb.EchoRequest{EchoHeaders: []string{probeHeader}})
			if err != nil {
				return failErr("call", err)
			}
			return passIf(resp.GetHeaders()[probeHeader] == "probe", "handler saw no headers")
		},
	},
	{
		id:   "deadline",
		desc: "the client's context deadline reaches the handler",
		run: func(ctx context.Context, env scenarioEnv) result {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			resp, err := env.client.Echo(ctx, &compatpb.EchoRequest{})
			if err != nil {
				return failErr("call", err)
			}
			return passIf(resp.GetHasDeadline(), "handler had no deadline")
		},
	},
	{
		id:   "json-field-names",
		desc: "a JSON response uses proto field names (big_number), as ranger's server writes them",
		run: func(ctx context.Context, env scenarioEnv) result {
			if !env.kind.rangerJSON {
				return na("")
			}
			if _, err := env.client.Echo(ctx, &compatpb.EchoRequest{BigNumber: 1}); err != nil {
				return failErr("call", err)
			}
			_, body := env.http.last()
			switch {
			case bytes.Contains(body, []byte(`"big_number"`)):
				return ok()
			case bytes.Contains(body, []byte(`"bigNumber"`)):
				return failf("lowerCamelCase (bigNumber)")
			default:
				return failf("body: %s", truncate(string(body), 40))
			}
		},
	},
	{
		id:   "large-message",
		desc: "a 6 MiB request and response",
		run: func(ctx context.Context, env scenarioEnv) result {
			req := &compatpb.EchoRequest{Padding: bytes.Repeat([]byte{'x'}, 6<<20)}
			resp, err := env.client.Echo(ctx, req)
			if err != nil {
				if inspectError(err).code == codes.ResourceExhausted {
					// The message names the exact size, which varies by a
					// few bytes with the headers; keep the matrix stable.
					return failf("ResourceExhausted: over the 4 MiB default read limit")
				}
				return failErr("call", err)
			}
			return passIf(len(resp.GetEcho().GetPadding()) == 6<<20, "short response")
		},
	},
	{
		id:   "unknown-method",
		desc: "calling a method the server lacks (newer client, older server) fails with NotFound or Unimplemented",
		run: func(ctx context.Context, env scenarioEnv) result {
			err := env.client.Missing(ctx)
			got := inspectError(err)
			return passIf(err != nil && (got.code == codes.NotFound || got.code == codes.Unimplemented), "got %s", got.code)
		},
	},
	{
		id:   "bearer-plugin",
		desc: "a ranger client plugin's header (statictoken) reaches the handler",
		plugins: func(*testing.T) []ranger.ClientPlugin {
			return []ranger.ClientPlugin{statictoken.NewRangerPlugin("s3cr3t")}
		},
		run: func(ctx context.Context, env scenarioEnv) result {
			resp, err := env.client.Echo(ctx, &compatpb.EchoRequest{EchoHeaders: []string{"Authorization"}})
			if err != nil {
				return failErr("call", err)
			}
			return passIf(resp.GetHeaders()["Authorization"] == "Bearer s3cr3t", "handler saw no Authorization")
		},
	},
	{
		id:      "guard-signed",
		desc:    "behind rangerguard, a request signed by the cert plugin (JWT over the body hash) authenticates and the handler sees the user",
		guard:   true,
		plugins: certPlugin,
		run: func(ctx context.Context, env scenarioEnv) result {
			resp, err := env.client.Echo(ctx, &compatpb.EchoRequest{Text: "signed"})
			if err != nil {
				return failErr("call", err)
			}
			return passIf(resp.GetSubject() == certSubject, "handler saw no user")
		},
	},
	{
		id:    "guard-denied",
		desc:  "behind rangerguard, an unsigned request fails with Unauthenticated",
		guard: true,
		run: func(ctx context.Context, env scenarioEnv) result {
			_, err := env.client.Echo(ctx, &compatpb.EchoRequest{})
			got := inspectError(err)
			return passIf(err != nil && got.code == codes.Unauthenticated, "got %s", got)
		},
	},
}

func certPlugin(t *testing.T) []ranger.ClientPlugin {
	key, err := crypto.PrivateKeyFromFile(privateKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	p, err := cert.NewRangerPlugin(cert.ClientConfig{PrivateKey: key, Issuer: "testissuer", Subject: certSubject, Kid: "1"})
	if err != nil {
		t.Fatal(err)
	}
	return []ranger.ClientPlugin{p}
}

// TestMatrix runs every scenario for every client against every server, and
// checks the outcome against MATRIX.md. Run with -update to rewrite it.
func TestMatrix(t *testing.T) {
	results := map[string]map[string]map[string]result{} // server → scenario → client
	for _, sk := range serverKinds {
		results[sk.name] = map[string]map[string]result{}
		servers := map[bool]*httptest.Server{}
		for _, sc := range scenarios {
			results[sk.name][sc.id] = map[string]result{}
			ts, ok := servers[sc.guard]
			if !ok {
				ts = startServer(t, sk.handler(), sc.guard)
				servers[sc.guard] = ts
			}
			for _, ck := range clientKinds {
				t.Run(sk.name+"/"+sc.id+"/"+ck.name, func(t *testing.T) {
					rec := &recorder{next: ts.Client(), inject: http.Header{probeHeader: {"probe"}}}
					var plugins []ranger.ClientPlugin
					if sc.plugins != nil {
						plugins = sc.plugins(t)
					}
					env := scenarioEnv{
						client: ck.build(clientEnv{baseURL: ts.URL + "/api", http: rec, plugins: plugins}),
						http:   rec,
						kind:   ck,
					}
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					r := sc.run(ctx, env)
					results[sk.name][sc.id][ck.name] = r
					t.Logf("%s", cell(r))
				})
			}
		}
	}

	// The promise of the bridge: for every client, it does at least as well
	// as the better of the two servers it replaces.
	for _, sc := range scenarios {
		for _, ck := range clientKinds {
			bridge := results["bridge"][sc.id][ck.name]
			for _, baseline := range []string{"ranger", "connect"} {
				if results[baseline][sc.id][ck.name].is(pass) && !bridge.is(pass) {
					t.Errorf("bridge regresses %s/%s against the %s server: %s", sc.id, ck.name, baseline, bridge.note)
				}
			}
		}
	}

	// With the flag on the ranger engine, the switch answers ranger clients
	// exactly as the ranger server does, and Connect clients as the bridge.
	for _, sc := range scenarios {
		for _, ck := range clientKinds {
			want := "bridge"
			if ck.name == "ranger" || ck.name == "ranger-json" || ck.name == "connect+wire" {
				want = "ranger"
			}
			if got, exp := results["switch"][sc.id][ck.name], results[want][sc.id][ck.name]; got != exp {
				t.Errorf("switch differs from %s for %s/%s: %q, want %q", want, sc.id, ck.name, cell(got), cell(exp))
			}
		}
	}

	got := renderMatrix(results)
	if *update {
		if err := os.WriteFile(matrixFile, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(matrixFile)
	if err != nil {
		t.Fatalf("%v (run: go test -run TestMatrix -update)", err)
	}
	if diff := cmp.Diff(string(want), got); diff != "" {
		t.Errorf("%s is out of date; run go test -run TestMatrix -update (-want +got):\n%s", matrixFile, diff)
	}
}
