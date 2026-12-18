package keychainserver

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/elloloop/keychain/internal/observability"
	"github.com/elloloop/keychain/keychainserver/store"
)

func tracerFromProvider(tp trace.TracerProvider) trace.Tracer {
	if tp == nil {
		tp = tracenoop.NewTracerProvider()
	}
	return tp.Tracer(observability.InstrumentationScope)
}

func wrapStoreWithTracer(st store.Store, tp trace.TracerProvider) store.Store {
	return &tracedStore{
		next:   st,
		tracer: tracerFromProvider(tp),
	}
}

func wrapRateLimiterWithTracer(rl RateLimiter, tp trace.TracerProvider) RateLimiter {
	if rl == nil {
		return nil
	}
	return &tracedRateLimiter{
		next:   rl,
		tracer: tracerFromProvider(tp),
	}
}

func endClientSpan(sp trace.Span, err error) {
	if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrDepleted) {
		sp.RecordError(err)
		sp.SetStatus(otelcodes.Error, err.Error())
	}
	sp.End()
}

type tracedStore struct {
	next   store.Store
	tracer trace.Tracer
}

func (s *tracedStore) startDB(ctx context.Context, op string) (context.Context, trace.Span) {
	return s.tracer.Start(ctx, "db."+op,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("db.system.name", "keychain.store"),
			attribute.String("db.operation.name", op),
		),
	)
}

func (s *tracedStore) CreateWorkspace(ctx context.Context, w store.Workspace) (store.Workspace, error) {
	ctx, sp := s.startDB(ctx, "CreateWorkspace")
	res, err := s.next.CreateWorkspace(ctx, w)
	endClientSpan(sp, err)
	return res, err
}

func (s *tracedStore) GetWorkspace(ctx context.Context, id string) (store.Workspace, error) {
	ctx, sp := s.startDB(ctx, "GetWorkspace")
	res, err := s.next.GetWorkspace(ctx, id)
	endClientSpan(sp, err)
	return res, err
}

func (s *tracedStore) CreateAPI(ctx context.Context, a store.API) (store.API, error) {
	ctx, sp := s.startDB(ctx, "CreateAPI")
	res, err := s.next.CreateAPI(ctx, a)
	endClientSpan(sp, err)
	return res, err
}

func (s *tracedStore) GetAPI(ctx context.Context, id string) (store.API, error) {
	ctx, sp := s.startDB(ctx, "GetAPI")
	res, err := s.next.GetAPI(ctx, id)
	endClientSpan(sp, err)
	return res, err
}

func (s *tracedStore) CreateKey(ctx context.Context, k store.Key) (store.Key, error) {
	ctx, sp := s.startDB(ctx, "CreateKey")
	res, err := s.next.CreateKey(ctx, k)
	endClientSpan(sp, err)
	return res, err
}

func (s *tracedStore) GetKeyByID(ctx context.Context, id string) (store.Key, error) {
	ctx, sp := s.startDB(ctx, "GetKeyByID")
	res, err := s.next.GetKeyByID(ctx, id)
	endClientSpan(sp, err)
	return res, err
}

func (s *tracedStore) GetKeyByHash(ctx context.Context, hash []byte) (store.Key, error) {
	ctx, sp := s.startDB(ctx, "GetKeyByHash")
	res, err := s.next.GetKeyByHash(ctx, hash)
	endClientSpan(sp, err)
	return res, err
}

func (s *tracedStore) RevokeKey(ctx context.Context, id string) error {
	ctx, sp := s.startDB(ctx, "RevokeKey")
	err := s.next.RevokeKey(ctx, id)
	endClientSpan(sp, err)
	return err
}

func (s *tracedStore) RotateKey(ctx context.Context, id string, newHash []byte) (store.Key, error) {
	ctx, sp := s.startDB(ctx, "RotateKey")
	res, err := s.next.RotateKey(ctx, id, newHash)
	endClientSpan(sp, err)
	return res, err
}

func (s *tracedStore) ListKeys(ctx context.Context, opts store.ListKeysOpts) (store.ListKeysResult, error) {
	ctx, sp := s.startDB(ctx, "ListKeys")
	res, err := s.next.ListKeys(ctx, opts)
	endClientSpan(sp, err)
	return res, err
}

func (s *tracedStore) TouchLastVerified(ctx context.Context, id string, at time.Time) error {
	ctx, sp := s.startDB(ctx, "TouchLastVerified")
	err := s.next.TouchLastVerified(ctx, id, at)
	endClientSpan(sp, err)
	return err
}

func (s *tracedStore) DecrementRemainingUses(ctx context.Context, id string) (int64, error) {
	ctx, sp := s.startDB(ctx, "DecrementRemainingUses")
	res, err := s.next.DecrementRemainingUses(ctx, id)
	endClientSpan(sp, err)
	return res, err
}

type tracedRateLimiter struct {
	next   RateLimiter
	tracer trace.Tracer
}

func (r *tracedRateLimiter) Consume(ctx context.Context, refs []store.LimitRef, cost int64, requestID string) ([]LimitDecision, error) {
	ctx, sp := r.tracer.Start(ctx, "rate_limiter.Consume",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("rpc.system", "grpc"),
			attribute.Int("ratelimiter.ref_count", len(refs)),
			attribute.Int64("ratelimiter.cost", cost),
		),
	)
	res, err := r.next.Consume(ctx, refs, cost, requestID)
	endClientSpan(sp, err)
	return res, err
}
