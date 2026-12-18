package observability

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
)

// Metrics records keychain RPC, verification, store, and rate-limiter telemetry
// to both Prometheus collectors and an OpenTelemetry MeterProvider using the
// same metric names and low-cardinality labels.
type Metrics struct {
	rpcRequests   *prometheus.CounterVec
	rpcDuration   *prometheus.HistogramVec
	verifyResults *prometheus.CounterVec
	storeOps      *prometheus.CounterVec
	storeDuration *prometheus.HistogramVec
	rlConsume     *prometheus.CounterVec

	otelRPCRequests   metric.Int64Counter
	otelRPCDuration   metric.Float64Histogram
	otelVerifyResults metric.Int64Counter
	otelStoreOps      metric.Int64Counter
	otelStoreDuration metric.Float64Histogram
	otelRLConsume     metric.Int64Counter
}

// NewMetrics registers keychain metrics onto reg (or an isolated registry when
// reg is nil) and binds OTel instruments onto mp (or a no-op provider when nil).
// Existing Prometheus collectors with the same name on reg are reused so
// multiple components sharing a registry do not collide.
func NewMetrics(reg prometheus.Registerer, mp metric.MeterProvider) (*Metrics, error) {
	if reg == nil {
		reg = prometheus.NewRegistry()
	}
	if mp == nil {
		mp = metricnoop.NewMeterProvider()
	}

	m := &Metrics{}
	var err error

	if m.rpcRequests, err = registerOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "keychain_rpc_requests_total",
		Help: "Total gRPC requests handled by keychain.",
	}, []string{"method", "code"})); err != nil {
		return nil, fmt.Errorf("register keychain_rpc_requests_total: %w", err)
	}
	if m.rpcDuration, err = registerOrReuse(reg, prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "keychain_rpc_duration_seconds",
		Help:    "Duration of gRPC requests handled by keychain in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"method", "code"})); err != nil {
		return nil, fmt.Errorf("register keychain_rpc_duration_seconds: %w", err)
	}
	if m.verifyResults, err = registerOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "keychain_verify_results_total",
		Help: "Total VerifyKey outcomes classified by result.",
	}, []string{"result"})); err != nil {
		return nil, fmt.Errorf("register keychain_verify_results_total: %w", err)
	}
	if m.storeOps, err = registerOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "keychain_store_op_total",
		Help: "Total store operations classified by operation and result.",
	}, []string{"operation", "result"})); err != nil {
		return nil, fmt.Errorf("register keychain_store_op_total: %w", err)
	}
	if m.storeDuration, err = registerOrReuse(reg, prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "keychain_store_op_duration_seconds",
		Help:    "Duration of store operations in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"operation", "result"})); err != nil {
		return nil, fmt.Errorf("register keychain_store_op_duration_seconds: %w", err)
	}
	if m.rlConsume, err = registerOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "keychain_ratelimiter_consume_total",
		Help: "Total rate-limiter Consume calls classified by result.",
	}, []string{"result"})); err != nil {
		return nil, fmt.Errorf("register keychain_ratelimiter_consume_total: %w", err)
	}

	if err := m.initOTel(mp.Meter(InstrumentationScope)); err != nil {
		return nil, err
	}
	return m, nil
}

func registerOrReuse[T prometheus.Collector](reg prometheus.Registerer, c T) (T, error) {
	if err := reg.Register(c); err != nil {
		var are prometheus.AlreadyRegisteredError
		if errors.As(err, &are) {
			if existing, ok := are.ExistingCollector.(T); ok {
				return existing, nil
			}
		}
		var zero T
		return zero, err
	}
	return c, nil
}

func (m *Metrics) initOTel(meter metric.Meter) error {
	var errs []error
	addCounter(meter, "keychain_rpc_requests_total", "Total gRPC requests handled by keychain.", &m.otelRPCRequests, &errs)
	addHistogram(meter, "keychain_rpc_duration_seconds", "Duration of gRPC requests handled by keychain in seconds.", &m.otelRPCDuration, &errs)
	addCounter(meter, "keychain_verify_results_total", "Total VerifyKey outcomes classified by result.", &m.otelVerifyResults, &errs)
	addCounter(meter, "keychain_store_op_total", "Total store operations classified by operation and result.", &m.otelStoreOps, &errs)
	addHistogram(meter, "keychain_store_op_duration_seconds", "Duration of store operations in seconds.", &m.otelStoreDuration, &errs)
	addCounter(meter, "keychain_ratelimiter_consume_total", "Total rate-limiter Consume calls classified by result.", &m.otelRLConsume, &errs)
	return errors.Join(errs...)
}

func addCounter(meter metric.Meter, name, desc string, dst *metric.Int64Counter, errs *[]error) {
	c, err := meter.Int64Counter(name, metric.WithDescription(desc))
	if err != nil {
		*errs = append(*errs, err)
	}
	*dst = c
}

func addHistogram(meter metric.Meter, name, desc string, dst *metric.Float64Histogram, errs *[]error) {
	h, err := meter.Float64Histogram(name, metric.WithDescription(desc), metric.WithUnit("s"))
	if err != nil {
		*errs = append(*errs, err)
	}
	*dst = h
}

// RecordRPC records an RPC completion count and latency.
func (m *Metrics) RecordRPC(ctx context.Context, method, code string, dur time.Duration) {
	if m == nil {
		return
	}
	m.rpcRequests.WithLabelValues(method, code).Inc()
	m.rpcDuration.WithLabelValues(method, code).Observe(dur.Seconds())

	attrs := metric.WithAttributes(
		attribute.String("method", method),
		attribute.String("code", code),
	)
	m.otelRPCRequests.Add(ctx, 1, attrs)
	m.otelRPCDuration.Record(ctx, dur.Seconds(), attrs)
}

// RecordVerifyResult records the normalized VerifyKey result label.
func (m *Metrics) RecordVerifyResult(ctx context.Context, result string) {
	if m == nil {
		return
	}
	m.verifyResults.WithLabelValues(result).Inc()
	m.otelVerifyResults.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

// RecordStoreOp records a store operation count and latency.
func (m *Metrics) RecordStoreOp(ctx context.Context, operation, result string, dur time.Duration) {
	if m == nil {
		return
	}
	m.storeOps.WithLabelValues(operation, result).Inc()
	m.storeDuration.WithLabelValues(operation, result).Observe(dur.Seconds())

	attrs := metric.WithAttributes(
		attribute.String("operation", operation),
		attribute.String("result", result),
	)
	m.otelStoreOps.Add(ctx, 1, attrs)
	m.otelStoreDuration.Record(ctx, dur.Seconds(), attrs)
}

// RecordRateLimiterConsume records a rate-limiter Consume outcome.
func (m *Metrics) RecordRateLimiterConsume(ctx context.Context, result string) {
	if m == nil {
		return
	}
	m.rlConsume.WithLabelValues(result).Inc()
	m.otelRLConsume.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}
