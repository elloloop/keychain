package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/trace"
	collogpb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	apikeyv1 "github.com/elloloop/keychain/gen/apikey/v1"
	"github.com/elloloop/keychain/internal/config"
	"github.com/elloloop/keychain/internal/observability"
	"github.com/elloloop/keychain/keychainserver"
	"github.com/elloloop/keychain/keychainserver/store"
	"github.com/elloloop/keychain/keychainserver/store/memory"
)

type fakeOTLPCollector struct {
	mu      sync.Mutex
	traces  []*coltracepb.ExportTraceServiceRequest
	metrics []*colmetricpb.ExportMetricsServiceRequest
	logs    []*collogpb.ExportLogsServiceRequest
	raw     []string
}

func (c *fakeOTLPCollector) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/traces", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req coltracepb.ExportTraceServiceRequest
		_ = proto.Unmarshal(body, &req)
		c.mu.Lock()
		c.traces = append(c.traces, &req)
		c.raw = append(c.raw, string(body))
		c.mu.Unlock()
		resp, _ := proto.Marshal(&coltracepb.ExportTraceServiceResponse{})
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(resp)
	})
	mux.HandleFunc("/v1/metrics", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req colmetricpb.ExportMetricsServiceRequest
		_ = proto.Unmarshal(body, &req)
		c.mu.Lock()
		c.metrics = append(c.metrics, &req)
		c.raw = append(c.raw, string(body))
		c.mu.Unlock()
		resp, _ := proto.Marshal(&colmetricpb.ExportMetricsServiceResponse{})
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(resp)
	})
	mux.HandleFunc("/v1/logs", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req collogpb.ExportLogsServiceRequest
		_ = proto.Unmarshal(body, &req)
		c.mu.Lock()
		c.logs = append(c.logs, &req)
		c.raw = append(c.raw, string(body))
		c.mu.Unlock()
		resp, _ := proto.Marshal(&collogpb.ExportLogsServiceResponse{})
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(resp)
	})
	return mux
}

func (c *fakeOTLPCollector) spanNamesAndLinks() (spans []*tracepb.Span) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, req := range c.traces {
		for _, rs := range req.GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				spans = append(spans, ss.GetSpans()...)
			}
		}
	}
	return spans
}

func (c *fakeOTLPCollector) metricNames() map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]bool{}
	for _, req := range c.metrics {
		for _, rm := range req.GetResourceMetrics() {
			for _, sm := range rm.GetScopeMetrics() {
				for _, m := range sm.GetMetrics() {
					out[m.GetName()] = true
				}
			}
		}
	}
	return out
}

func (c *fakeOTLPCollector) logBodies() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, req := range c.logs {
		for _, rl := range req.GetResourceLogs() {
			for _, sl := range rl.GetScopeLogs() {
				for _, lr := range sl.GetLogRecords() {
					out = append(out, lr.GetBody().GetStringValue())
				}
			}
		}
	}
	return out
}

type faultInjectStore struct {
	store.Store
	faultKeyID string
}

func (s *faultInjectStore) GetKeyByID(ctx context.Context, id string) (store.Key, error) {
	if id == s.faultKeyID {
		return store.Key{}, errors.New("backing store timeout")
	}
	return s.Store.GetKeyByID(ctx, id)
}

func TestE2E_FakeOTLPCollector_SucceedRefusedFail(t *testing.T) {
	collector := &fakeOTLPCollector{}
	collectorSrv := httptest.NewServer(collector.handler())
	defer collectorSrv.Close()

	t.Setenv("OTEL_SERVICE_NAME", "keychain")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collectorSrv.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")

	var stdoutBuf bytes.Buffer
	tel, err := observability.Setup(context.Background(), observability.SetupOptions{
		Level:        slogLevel("info"),
		Version:      "0.2.12",
		StdoutWriter: &stdoutBuf,
	})
	if err != nil {
		t.Fatalf("observability.Setup: %v", err)
	}
	if !tel.Enabled {
		t.Fatal("expected tel.Enabled = true")
	}

	reg := prometheus.NewRegistry()
	rpcMetrics, err := observability.NewMetrics(reg, tel.MeterProvider)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}

	st := &faultInjectStore{
		Store:      memory.New(),
		faultKeyID: "key_fault",
	}
	kc, err := keychainserver.New(context.Background(), keychainserver.Options{
		Store:             st,
		Logger:            tel.Logger,
		TracerProvider:    tel.TracerProvider,
		MeterProvider:     tel.MeterProvider,
		MetricsRegisterer: reg,
	})
	if err != nil {
		t.Fatalf("keychainserver.New: %v", err)
	}

	cfg := config.Config{
		GRPCBindAddr:         "127.0.0.1:0",
		MetricsBindAddr:      "127.0.0.1:0",
		TraceTrustedCallers:  []string{"spiffe://example.test/trusted-caller"},
		TraceTrustAllCallers: false,
	}
	grpcSrv := grpc.NewServer(grpc.UnaryInterceptor(observability.UnaryServerInterceptor(observability.UnaryConfig{
		Logger:          tel.Logger,
		TracerProvider:  tel.TracerProvider,
		Metrics:         rpcMetrics,
		TrustedCallers:  cfg.TraceTrustedCallers,
		TrustAllCallers: cfg.TraceTrustAllCallers,
		ResolvePeer: func(ctx context.Context) (string, []string) {
			md, _ := metadata.FromIncomingContext(ctx)
			if vals := md.Get("x-test-caller"); len(vals) > 0 {
				return vals[0], vals
			}
			return "anonymous", nil
		},
	})))
	apikeyv1.RegisterApiKeyServiceServer(grpcSrv, kc)

	lis, err := net.Listen("tcp", cfg.GRPCBindAddr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = grpcSrv.Serve(lis) }()

	metricsSrv := startMetricsServerWithGatherer(context.Background(), "127.0.0.1:0", tel.Logger, reg)
	t.Cleanup(func() { _ = metricsSrv.Close() })

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer func() { _ = conn.Close() }()
	client := apikeyv1.NewApiKeyServiceClient(conn)

	// Seed workspace, API, and key.
	wsResp, err := client.CreateWorkspace(context.Background(), &apikeyv1.CreateWorkspaceRequest{
		Name:             "acme",
		OwnerPrincipalId: "owner_1",
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	apiResp, err := client.CreateApi(context.Background(), &apikeyv1.CreateApiRequest{
		WorkspaceId: wsResp.GetWorkspace().GetWorkspaceId(),
		Name:        "api",
		KeyPrefix:   "ck_",
	})
	if err != nil {
		t.Fatalf("CreateApi: %v", err)
	}
	keyResp, err := client.CreateKey(context.Background(), &apikeyv1.CreateKeyRequest{
		ApiId:            apiResp.GetApi().GetApiId(),
		OwnerPrincipalId: "user@example.com",
	})
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	// 1. SUCCEED: valid key with untrusted caller traceparent -> new root trace linked to caller's trace.
	untrustedCallerTraceID := "4bf92f3577b34da6a3ce929d0e0e4736"
	untrustedCtx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
		"traceparent", "00-"+untrustedCallerTraceID+"-00f067aa0ba902b7-01",
		"x-request-id", "req-succeed-1",
		"x-test-caller", "untrusted-service",
		"x-api-key", keyResp.GetPlaintext(),
	))
	vResp, err := client.VerifyKey(untrustedCtx, &apikeyv1.VerifyKeyRequest{Plaintext: keyResp.GetPlaintext()})
	if err != nil || !vResp.GetValid() {
		t.Fatalf("VerifyKey valid = (%v, %v)", vResp, err)
	}

	// Also verify trusted caller joins the caller's trace directly.
	trustedCallerTraceID := "aaaaaaaaaaaa44448888bbbbbbbbbbbb"
	trustedCtx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
		"traceparent", "00-"+trustedCallerTraceID+"-1111222233334444-01",
		"x-request-id", "req-trusted-1",
		"x-test-caller", "spiffe://example.test/trusted-caller",
	))
	if _, err := client.GetKey(trustedCtx, &apikeyv1.GetKeyRequest{KeyId: keyResp.GetKey().GetKeyId()}); err != nil {
		t.Fatalf("GetKey trusted: %v", err)
	}

	// 2. REFUSED: verify unknown key AND lookup missing key.
	refusedCtx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
		"x-request-id", "req-refused-1",
		"x-test-caller", "gateway-service",
	))
	badVerify, err := client.VerifyKey(refusedCtx, &apikeyv1.VerifyKeyRequest{Plaintext: "ck_invalid_secret_token"})
	if err != nil || badVerify.GetResult() != apikeyv1.VerifyResult_VERIFY_RESULT_NOT_FOUND {
		t.Fatalf("VerifyKey missing = (%v, %v)", badVerify, err)
	}

	// 3. FAIL: injected backing-store failure triggers Internal status and request_error log.
	failCtx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
		"x-request-id", "req-fail-1",
		"x-test-caller", "gateway-service",
	))
	_, err = client.GetKey(failCtx, &apikeyv1.GetKeyRequest{KeyId: "key_fault"})
	if status.Code(err) != codes.Internal {
		t.Fatalf("GetKey fault code = %v, want Internal", status.Code(err))
	}

	// Scrape Prometheus /metrics before shutdown flush.
	metricsReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	metricsRec := httptest.NewRecorder()
	metricsSrv.Handler.ServeHTTP(metricsRec, metricsReq)
	if metricsRec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", metricsRec.Code)
	}
	metricsBody := metricsRec.Body.String()

	grpcSrv.GracefulStop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tel.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("tel.Shutdown: %v", err)
	}

	// Check stdout JSON logs.
	type logEntry struct {
		Msg               string   `json:"msg"`
		Method            string   `json:"method"`
		ResultCode        string   `json:"result_code"`
		DurationMS        *int64   `json:"duration_ms"`
		TraceID           string   `json:"trace_id"`
		CallerTraceID     string   `json:"caller_trace_id"`
		RequestID         string   `json:"request_id"`
		CallingService    string   `json:"calling_service"`
		VerifiedCallerIDs []string `json:"verified_caller_ids"`
		ReasonCode        string   `json:"reason_code"`
		Cause             string   `json:"cause"`
	}
	var entries []logEntry
	for _, line := range strings.Split(strings.TrimSpace(stdoutBuf.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e logEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("invalid JSON line %q: %v", line, err)
		}
		entries = append(entries, e)
	}

	hasSucceedLog := false
	hasRefusalLog := false
	hasFailErrLog := false
	hasFailReqLog := false
	for _, e := range entries {
		if e.Msg == "request" && e.RequestID == "req-succeed-1" && e.ResultCode == "ok" && e.Method == "/apikey.v1.ApiKeyService/VerifyKey" {
			if e.DurationMS == nil || e.TraceID == "" || e.CallerTraceID != untrustedCallerTraceID || e.CallingService != "untrusted-service" || !slices.Contains(e.VerifiedCallerIDs, "untrusted-service") {
				t.Fatalf("unexpected succeed log fields: %+v", e)
			}
			hasSucceedLog = true
		}
		if e.Msg == "refusal" && e.RequestID == "req-refused-1" && e.ReasonCode == "not_found" {
			hasRefusalLog = true
		}
		if e.Msg == "request_error" && e.RequestID == "req-fail-1" && strings.Contains(e.Cause, "backing store timeout") {
			hasFailErrLog = true
		}
		if e.Msg == "request" && e.RequestID == "req-fail-1" && e.ResultCode == "internal" {
			hasFailReqLog = true
		}
	}
	if !hasSucceedLog || !hasRefusalLog || !hasFailErrLog || !hasFailReqLog {
		t.Fatalf("missing expected stdout JSON log lines (succeed=%v refusal=%v failErr=%v failReq=%v)\n%s",
			hasSucceedLog, hasRefusalLog, hasFailErrLog, hasFailReqLog, stdoutBuf.String())
	}

	// Check OTLP exported logs.
	otlpLogs := collector.logBodies()
	for _, want := range []string{"request", "refusal", "request_error"} {
		if !slices.Contains(otlpLogs, want) {
			t.Fatalf("missing OTLP log body %q (saw %+v)", want, otlpLogs)
		}
	}

	// Check OTLP exported traces (server, db client, linked untrusted trace, joined trusted trace, fault error).
	spans := collector.spanNamesAndLinks()
	var sawVerifySpan, sawDBSpan, sawLinkedUntrusted, sawJoinedTrusted, sawFaultSpan bool
	for _, sp := range spans {
		traceIDHex := trace.TraceID(sp.GetTraceId()).String()
		switch sp.GetName() {
		case "/apikey.v1.ApiKeyService/VerifyKey":
			sawVerifySpan = true
			if sp.GetKind() == tracepb.Span_SPAN_KIND_SERVER && len(sp.GetLinks()) == 1 {
				if linkTID := trace.TraceID(sp.GetLinks()[0].GetTraceId()).String(); linkTID == untrustedCallerTraceID && traceIDHex != untrustedCallerTraceID {
					sawLinkedUntrusted = true
				}
			}
		case "/apikey.v1.ApiKeyService/GetKey":
			if traceIDHex == trustedCallerTraceID {
				sawJoinedTrusted = true
			}
			if sp.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR {
				sawFaultSpan = true
			}
		case "db.GetKeyByHash":
			if sp.GetKind() == tracepb.Span_SPAN_KIND_CLIENT {
				sawDBSpan = true
			}
		}
	}
	if !sawVerifySpan || !sawDBSpan || !sawLinkedUntrusted || !sawJoinedTrusted || !sawFaultSpan {
		t.Fatalf("missing expected OTLP spans (verify=%v db=%v linked=%v joined=%v fault=%v)",
			sawVerifySpan, sawDBSpan, sawLinkedUntrusted, sawJoinedTrusted, sawFaultSpan)
	}

	// Check Prometheus scrape & OTLP pushed metrics match names.
	otlpMetrics := collector.metricNames()
	for _, metricName := range []string{
		"keychain_rpc_requests_total",
		"keychain_rpc_duration_seconds",
		"keychain_verify_results_total",
		"keychain_store_op_total",
		"keychain_store_op_duration_seconds",
	} {
		if !strings.Contains(metricsBody, metricName) {
			t.Fatalf("Prometheus /metrics missing %q", metricName)
		}
		if !otlpMetrics[metricName] {
			t.Fatalf("OTLP exported metrics missing %q (saw %+v)", metricName, otlpMetrics)
		}
	}
	if !strings.Contains(metricsBody, `result="valid"`) || !strings.Contains(metricsBody, `result="not_found"`) || !strings.Contains(metricsBody, `code="internal"`) {
		t.Fatalf("Prometheus /metrics missing succeed/refusal/fault dimensions:\n%s", metricsBody)
	}

	// Privacy verification across stdout, Prometheus scrape, and OTLP collector payloads.
	collector.mu.Lock()
	rawAll := strings.Join(collector.raw, "\n")
	collector.mu.Unlock()
	combinedTelemetry := fmt.Sprintf("%s\n%s\n%s", stdoutBuf.String(), metricsBody, rawAll)
	for _, secretOrPII := range []string{
		keyResp.GetPlaintext(),
		"ck_invalid_secret_token",
		"user@example.com",
		"127.0.0.1",
	} {
		if strings.Contains(combinedTelemetry, secretOrPII) {
			t.Fatalf("telemetry leaked sensitive/PII string %q", secretOrPII)
		}
	}
}
