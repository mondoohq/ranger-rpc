// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package compat_test

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/compat/compatpb"
	"go.mondoo.com/ranger-rpc/compat/compatpb/compatpbconnect"
	"go.mondoo.com/ranger-rpc/rangerconnect"
	"google.golang.org/protobuf/proto"
)

// TestEngineSwitchUnderLoad calls the switch from many clients at once while
// the flag flips between the engines, and checks every answer, what the
// observer counted, and that nothing is left running afterwards. Run it with
// -race.
func TestEngineSwitchUnderLoad(t *testing.T) {
	if testing.Short() {
		t.Skip("load test")
	}
	before := runtime.NumGoroutine()

	var toggle rangerconnect.Toggle
	var observed [2]atomic.Int64 // ranger, connect
	srv := rangerconnect.NewServer()
	compatpbconnect.RegisterCompatServiceHandler(srv, service{})
	h, err := rangerconnect.NewHandler(srv,
		rangerconnect.WithLegacy(compatpb.NewCompatServiceServer(service{}), toggle.Select),
		rangerconnect.WithObserver(func(_ context.Context, o rangerconnect.Observation) {
			if o.Engine == rangerconnect.EngineConnect {
				observed[1].Add(1)
			} else {
				observed[0].Add(1)
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	ts := startServer(t, h, false)

	ctx, cancel := context.WithCancel(context.Background())
	var flipper sync.WaitGroup
	flipper.Go(func() {
		for i := 0; ctx.Err() == nil; i++ {
			toggle.Set([]rangerconnect.Engine{rangerconnect.EngineRanger, rangerconnect.EngineConnect}[i%2])
			time.Sleep(200 * time.Microsecond)
		}
	})

	const workers, calls = 24, 150
	var workerGroup sync.WaitGroup
	var made atomic.Int64
	for w := range workers {
		ck := clientKinds[w%len(clientKinds)]
		workerGroup.Go(func() {
			c := ck.build(clientEnv{baseURL: ts.URL + "/api", http: &recorder{next: ts.Client()}})
			for i := range calls {
				callCtx, callCancel := context.WithTimeout(ctx, 30*time.Second)
				err := checkCall(callCtx, c, w, i)
				callCancel()
				made.Add(1)
				if err != nil {
					t.Errorf("%s worker %d call %d: %v", ck.name, w, i, err)
					return
				}
			}
		})
	}
	workerGroup.Wait()
	cancel()
	flipper.Wait()

	if r, c := observed[0].Load(), observed[1].Load(); r == 0 || c == 0 {
		t.Errorf("engines observed: ranger %d, connect %d; want both", r, c)
	}
	// Connect and gRPC clients use the Connect paths, which the observer
	// reports as the Connect engine: every call is counted once.
	if total := observed[0].Load() + observed[1].Load(); total != made.Load() {
		t.Errorf("observed %d calls, made %d", total, made.Load())
	}

	ts.Close()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before+5 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+5 {
		buf := make([]byte, 1<<20)
		t.Errorf("%d goroutines left, %d before:\n%s", n, before, buf[:runtime.Stack(buf, true)])
	}
}

// checkCall makes one call of three kinds, picked by i, and checks the answer.
func checkCall(ctx context.Context, c caller, w, i int) error {
	switch i % 3 {
	case 0:
		in := &compatpb.EchoRequest{
			Text: fmt.Sprintf("w%d-%d", w, i), BigNumber: int64(w)<<40 | int64(i),
			Children: map[string]*compatpb.Inner{"a": {Name: "a", Value: int64(i)}},
		}
		out, err := c.Echo(ctx, in)
		if err != nil {
			return err
		}
		if !proto.Equal(out.GetEcho(), in) {
			return fmt.Errorf("echo %v, want %v", out.GetEcho(), in)
		}
	case 1:
		want := codes.Code(1 + (w+i)%16)
		_, err := c.Fail(ctx, &compatpb.FailRequest{Code: int32(want), Message: "x"})
		if got := inspectError(err).code; got != want {
			return fmt.Errorf("code %s, want %s (%v)", got, want, err)
		}
	default:
		if _, err := c.Nothing(ctx, &compatpb.Empty{}); err != nil {
			return err
		}
	}
	return nil
}
