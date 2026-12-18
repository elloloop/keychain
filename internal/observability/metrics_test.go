package observability

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc"
)

func TestUnaryServerInterceptorRecordsMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := NewMetrics(reg, nil)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	interceptor := UnaryServerInterceptor(UnaryConfig{Metrics: m})
	_, err = interceptor(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/apikey.v1.ApiKeyService/VerifyKey"}, func(context.Context, any) (any, error) {
		return "ok", nil
	})
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	found := false
	for _, mf := range families {
		if mf.GetName() == "keychain_rpc_requests_total" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected keychain_rpc_requests_total after UnaryServerInterceptor call")
	}
}

func TestMetricsDualRecordingAndReuse(t *testing.T) {
	// Nil receiver calls must be safe no-ops.
	var nilMetrics *Metrics
	nilMetrics.RecordRPC(context.Background(), "/x", "ok", time.Millisecond)
	nilMetrics.RecordVerifyResult(context.Background(), "valid")
	nilMetrics.RecordStoreOp(context.Background(), "GetKey", "ok", time.Millisecond)
	nilMetrics.RecordRateLimiterConsume(context.Background(), "allowed")

	// Nil registerer and nil provider work out of the box.
	isolated, err := NewMetrics(nil, nil)
	if err != nil {
		t.Fatalf("NewMetrics(nil, nil): %v", err)
	}
	isolated.RecordVerifyResult(context.Background(), "valid")

	reg := prometheus.NewRegistry()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	m1, err := NewMetrics(reg, mp)
	if err != nil {
		t.Fatalf("NewMetrics(1): %v", err)
	}
	m2, err := NewMetrics(reg, mp)
	if err != nil {
		t.Fatalf("NewMetrics(2 reuse): %v", err)
	}

	ctx := context.Background()
	m1.RecordRPC(ctx, "/apikey.v1.ApiKeyService/VerifyKey", "ok", 12*time.Millisecond)
	m2.RecordVerifyResult(ctx, "valid")
	m1.RecordStoreOp(ctx, "GetKeyByHash", "ok", 3*time.Millisecond)
	m2.RecordRateLimiterConsume(ctx, "allowed")

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	promSeen := map[string]bool{}
	forbidden := map[string]bool{
		"user": true, "user_id": true, "tenant": true, "tenant_id": true,
		"workspace_id": true, "key_id": true, "email": true, "token": true,
	}
	for _, mf := range families {
		promSeen[mf.GetName()] = true
		for _, metricPB := range mf.GetMetric() {
			for _, lp := range metricPB.GetLabel() {
				if forbidden[lp.GetName()] {
					t.Fatalf("forbidden high-cardinality label %q on metric %s", lp.GetName(), mf.GetName())
				}
			}
		}
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	otelSeen := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			otelSeen[m.Name] = true
		}
	}

	for _, name := range []string{
		"keychain_rpc_requests_total",
		"keychain_rpc_duration_seconds",
		"keychain_verify_results_total",
		"keychain_store_op_total",
		"keychain_store_op_duration_seconds",
		"keychain_ratelimiter_consume_total",
	} {
		if !promSeen[name] {
			t.Fatalf("missing Prometheus metric %q (saw %+v)", name, promSeen)
		}
		if !otelSeen[name] {
			t.Fatalf("missing OTel metric %q (saw %+v)", name, otelSeen)
		}
	}
}

type nthFailRegisterer struct {
	failAt int
	calls  int
}

func (r *nthFailRegisterer) Register(prometheus.Collector) error {
	r.calls++
	if r.calls == r.failAt {
		return errors.New("register failed")
	}
	return nil
}

func (r *nthFailRegisterer) MustRegister(...prometheus.Collector) {}
func (r *nthFailRegisterer) Unregister(prometheus.Collector) bool { return false }

type errMeterProvider struct{ metricnoop.MeterProvider }

func (errMeterProvider) Meter(string, ...metric.MeterOption) metric.Meter {
	return errMeter{}
}

type errMeter struct{ metricnoop.Meter }

func (errMeter) Int64Counter(string, ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	return nil, errors.New("counter error")
}

func (errMeter) Float64Histogram(string, ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	return nil, errors.New("histogram error")
}

func TestMetricsRegistrationErrors(t *testing.T) {
	for failAt := 1; failAt <= 6; failAt++ {
		if _, err := NewMetrics(&nthFailRegisterer{failAt: failAt}, nil); err == nil {
			t.Fatalf("failAt=%d unexpectedly succeeded", failAt)
		}
	}
	if _, err := NewMetrics(prometheus.NewRegistry(), errMeterProvider{}); err == nil {
		t.Fatal("expected error from errMeterProvider")
	}
}
