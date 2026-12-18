package keychainserver_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	apikeyv1 "github.com/elloloop/keychain/gen/apikey/v1"
	"github.com/elloloop/keychain/keychainserver"
	"github.com/elloloop/keychain/keychainserver/store"
	"github.com/elloloop/keychain/keychainserver/store/memory"
)

func TestServerEmitsStoreAndRateLimiterChildSpans(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	st := memory.New()
	rl := &fakeRateLimiter{decisions: allowDecisions([]store.LimitRef{{LimitID: "req", ScopeKey: "ws"}})}
	svc, err := keychainserver.New(context.Background(), keychainserver.Options{
		Store:          st,
		RateLimiter:    rl,
		TracerProvider: tp,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ws, err := svc.CreateWorkspace(context.Background(), &apikeyv1.CreateWorkspaceRequest{Name: "acme", OwnerPrincipalId: "owner"})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	wsID := ws.GetWorkspace().GetWorkspaceId()
	if _, err := svc.GetWorkspace(context.Background(), &apikeyv1.GetWorkspaceRequest{WorkspaceId: wsID}); err != nil {
		t.Fatalf("GetWorkspace: %v", err)
	}
	api, err := svc.CreateApi(context.Background(), &apikeyv1.CreateApiRequest{WorkspaceId: wsID, Name: "api", KeyPrefix: "ck_"})
	if err != nil {
		t.Fatalf("CreateApi: %v", err)
	}
	apiID := api.GetApi().GetApiId()
	created, err := svc.CreateKey(context.Background(), &apikeyv1.CreateKeyRequest{
		ApiId:            apiID,
		OwnerPrincipalId: "owner",
		LimitRefs:        []*apikeyv1.LimitRef{{LimitId: "req", ScopeKey: "ws"}},
	})
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	keyID := created.GetKey().GetKeyId()
	if _, err := svc.GetKey(context.Background(), &apikeyv1.GetKeyRequest{KeyId: keyID}); err != nil {
		t.Fatalf("GetKey: %v", err)
	}
	if _, err := svc.ListKeys(context.Background(), &apikeyv1.ListKeysRequest{ApiId: apiID}); err != nil {
		t.Fatalf("ListKeys: %v", err)
	}
	vResp, err := svc.VerifyKey(context.Background(), &apikeyv1.VerifyKeyRequest{Plaintext: created.GetPlaintext()})
	if err != nil || !vResp.GetValid() {
		t.Fatalf("VerifyKey = (%v, %v)", vResp, err)
	}
	if _, err := svc.RotateKey(context.Background(), &apikeyv1.RotateKeyRequest{KeyId: keyID}); err != nil {
		t.Fatalf("RotateKey: %v", err)
	}
	if _, err := svc.RevokeKey(context.Background(), &apikeyv1.RevokeKeyRequest{KeyId: keyID}); err != nil {
		t.Fatalf("RevokeKey: %v", err)
	}

	// Simulate an internal store failure to exercise error recording on client spans.
	rl.err = errors.New("rl down")
	badSvc, _ := keychainserver.New(context.Background(), keychainserver.Options{
		Store:          errStore{Store: st},
		RateLimiter:    rl,
		TracerProvider: tp,
	})
	_, _ = badSvc.GetWorkspace(context.Background(), &apikeyv1.GetWorkspaceRequest{WorkspaceId: "x"})

	_ = tp.ForceFlush(context.Background())

	names := map[string]bool{}
	for _, sp := range sr.Ended() {
		names[sp.Name()] = true
	}
	for _, want := range []string{
		"db.CreateWorkspace",
		"db.GetWorkspace",
		"db.CreateAPI",
		"db.GetAPI",
		"db.CreateKey",
		"db.GetKeyByID",
		"db.GetKeyByHash",
		"db.ListKeys",
		"db.RevokeKey",
		"db.RotateKey",
		"db.TouchLastVerified",
		"rate_limiter.Consume",
	} {
		if !names[want] {
			t.Fatalf("missing child span %q (saw %+v)", want, names)
		}
	}
}

type errStore struct {
	store.Store
}

func (errStore) GetWorkspace(context.Context, string) (store.Workspace, error) {
	return store.Workspace{}, errors.New("db down")
}

func (errStore) TouchLastVerified(context.Context, string, time.Time) error {
	return errors.New("touch fail")
}

func TestServerRecordsPrometheusAndOTelMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	st := memory.New()
	rl := &fakeRateLimiter{}
	svc, err := keychainserver.New(context.Background(), keychainserver.Options{
		Store:             st,
		RateLimiter:       rl,
		MeterProvider:     mp,
		MetricsRegisterer: reg,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ws, err := svc.CreateWorkspace(context.Background(), &apikeyv1.CreateWorkspaceRequest{Name: "acme", OwnerPrincipalId: "owner"})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	api, err := svc.CreateApi(context.Background(), &apikeyv1.CreateApiRequest{
		WorkspaceId: ws.GetWorkspace().GetWorkspaceId(),
		Name:        "api",
		KeyPrefix:   "ck_",
	})
	if err != nil {
		t.Fatalf("CreateApi: %v", err)
	}
	refs := []*apikeyv1.LimitRef{{LimitId: "req", ScopeKey: "ws"}}
	created, err := svc.CreateKey(context.Background(), &apikeyv1.CreateKeyRequest{
		ApiId:            api.GetApi().GetApiId(),
		OwnerPrincipalId: "owner",
		LimitRefs:        refs,
	})
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	rl.decisions = allowDecisions([]store.LimitRef{{LimitID: "req", ScopeKey: "ws"}})
	if _, err := svc.VerifyKey(context.Background(), &apikeyv1.VerifyKeyRequest{Plaintext: created.GetPlaintext()}); err != nil {
		t.Fatalf("VerifyKey valid: %v", err)
	}

	rl.decisions = []keychainserver.LimitDecision{{LimitID: "req", ScopeKey: "ws", Allowed: false}}
	if _, err := svc.VerifyKey(context.Background(), &apikeyv1.VerifyKeyRequest{Plaintext: created.GetPlaintext()}); err != nil {
		t.Fatalf("VerifyKey denied: %v", err)
	}

	rl.err = errors.New("rl unavailable")
	_, _ = svc.VerifyKey(context.Background(), &apikeyv1.VerifyKeyRequest{Plaintext: created.GetPlaintext()})

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	promSeen := map[string]bool{}
	for _, mf := range families {
		promSeen[mf.GetName()] = true
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	otelSeen := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			otelSeen[m.Name] = true
		}
	}

	for _, name := range []string{
		"keychain_verify_results_total",
		"keychain_store_op_total",
		"keychain_store_op_duration_seconds",
		"keychain_ratelimiter_consume_total",
	} {
		if !promSeen[name] {
			t.Fatalf("missing Prometheus metric %q", name)
		}
		if !otelSeen[name] {
			t.Fatalf("missing OTel metric %q", name)
		}
	}
}
