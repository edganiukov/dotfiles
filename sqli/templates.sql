--- stacker traces [staging-clickhouse,prod-clickhouse]
SELECT
  ServiceName,
  SpanName,
  TraceId,
  Timestamp,
  StatusCode,
  SpanAttributes,
  ResourceAttributes
FROM internal_trace.otel_traces
WHERE ServiceName IN ('stacker')
ORDER BY Timestamp DESC
LIMIT 20;
--- trace by id [staging-clickhouse,prod-clickhouse]
SELECT
  Timestamp,
  TraceId,
  SpanId,
  ParentSpanId,
  TraceState,
  SpanName,
  SpanKind,
  ServiceName,
  Duration,
  StatusCode,
  StatusMessage,
  SpanAttributes,
  ResourceAttributes,
  ScopeName,
  ScopeVersion
FROM internal_trace.otel_traces
WHERE TraceId = '<id>'
ORDER BY Timestamp ASC;
--- volume instance [prod-backboard]
SELECT * FROM "VolumeInstance" WHERE "externalId" = '<id>';
--- query stacker info [prod-scylla,staging-scylla]
SELECT * FROM stacker WHERE id = '<id>';
