# Upgrade guide

## v0.2.12

### Opt-in OpenTelemetry observability (`OTEL_*`, `KEYCHAIN_TRACE_TRUSTED_CALLERS`, `KEYCHAIN_TRACE_TRUST_ALL_CALLERS`)

No breaking changes or database migrations are required.

- **Defaults:** OTLP trace, metric, and log export remain **off by default**. Standard `OTEL_*` environment variables (`OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT`, `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG`, `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES`) opt into OTLP export. Configured endpoints must use `http://` or `https://` without query strings, fragments, or userinfo.
- **Structured `stdout` JSON logs:** Logs now include `request` completion lines (`method`, `result_code`, `duration_ms`, `trace_id`, `request_id`, `calling_service`, `verified_caller_ids`), `refusal` lines with fixed `reason_code` values (`not_found`, `revoked`, `expired`, `depleted`, `forbidden`, `rate_limited`, `invalid_argument`, etc.), and `request_error` lines with internal `cause` details.
- **Trusted trace propagation:** `KEYCHAIN_TRACE_TRUSTED_CALLERS` (default empty) and `KEYCHAIN_TRACE_TRUST_ALL_CALLERS` (default `false`) control whether an incoming `traceparent` header is joined or treated as an untrusted caller trace linked via `trace.Link`.
- **Prometheus and OTLP metrics:** `KEYCHAIN_METRICS_ADDR` (default `:9091`) now exposes Prometheus metrics on `/metrics` alongside `/healthz`, and pushes the same low-cardinality metric families (`keychain_rpc_requests_total`, `keychain_rpc_duration_seconds`, `keychain_verify_results_total`, `keychain_store_op_total`, `keychain_store_op_duration_seconds`, `keychain_ratelimiter_consume_total`) over OTLP when configured.
