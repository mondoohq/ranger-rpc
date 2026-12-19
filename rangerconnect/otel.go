// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// durationBuckets are the histogram's boundaries in seconds. The SDK's
// defaults are meant for milliseconds: nearly every call would fall into
// their first buckets.
var durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// NewOtelObserver returns an Observer that records every call on meter:
//
//   - ranger.server.calls, a counter;
//   - ranger.server.duration, a histogram in seconds;
//
// both with the attributes ranger.engine, ranger.protocol, rpc.method (see
// Observation.Procedure), rpc.code (OK, NotFound, …) and
// http.response.status_code. Comparing ranger.engine=ranger with
// ranger.engine=connect per rpc.method shows whether the Connect engine
// answers as the ranger engine did.
func NewOtelObserver(meter metric.Meter) (Observer, error) {
	calls, err := meter.Int64Counter("ranger.server.calls",
		metric.WithDescription("RPC calls answered, by engine, protocol, method and code"),
		metric.WithUnit("{call}"))
	if err != nil {
		return nil, err
	}
	duration, err := meter.Float64Histogram("ranger.server.duration",
		metric.WithDescription("Time to answer an RPC call, by engine, protocol, method and code"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(durationBuckets...))
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, o Observation) {
		attrs := metric.WithAttributes(
			attribute.String("ranger.engine", string(o.Engine)),
			attribute.String("ranger.protocol", string(o.Protocol)),
			attribute.String("rpc.method", o.Procedure),
			attribute.String("rpc.code", o.Code.String()),
			attribute.Int("http.response.status_code", o.HTTPStatus),
		)
		calls.Add(ctx, 1, attrs)
		duration.Record(ctx, o.Duration.Seconds(), attrs)
	}, nil
}
