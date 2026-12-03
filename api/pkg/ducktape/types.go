package ducktape

const (
	ExecuteRoute = "/api/execute"
	QueryRoute   = "/api/query"
	AppendRoute  = "/api/append"
	PingRoute    = "/api/ping"

	// ZerobusAppendArrowRoute streams an Arrow IPC stream (a schema, then record batches) into a Databricks Delta
	// table through Zerobus's Arrow Flight path. The schema's field names and types must match the table's.
	ZerobusAppendArrowRoute = "/api/zerobus/append-arrow"

	// ZerobusCheckRoute opens a Zerobus stream for a table and closes it without writing, to check the endpoint, the
	// service principal's secret and its access to the table.
	ZerobusCheckRoute = "/api/zerobus/check"

	DuckDBConnectionStringHeader = "X-DuckDB-Connection-String"
	DuckDBDatabaseHeader         = "X-DuckDB-Database"
	DuckDBSchemaHeader           = "X-DuckDB-Schema"
	DuckDBTableHeader            = "X-DuckDB-Table"

	// IdempotencyKeyHeader carries a caller-provided idempotency key on /api/append.
	// Repeating a request with the same key (and the same target table) never produces
	// duplicate rows: the first successful response is replayed after a restart as well.
	// It is optional; requests without a key still get all-or-nothing transactional writes.
	IdempotencyKeyHeader = "X-Ducktape-Idempotency-Key"

	// ZerobusEndpointHeader is the workspace's Zerobus endpoint, such as https://<id>.zerobus.<region>.cloud.databricks.com.
	ZerobusEndpointHeader = "X-Zerobus-Endpoint"
	// ZerobusWorkspaceURLHeader is the workspace URL, used to get OAuth tokens.
	ZerobusWorkspaceURLHeader = "X-Zerobus-Workspace-URL"
	// ZerobusTableHeader is the target table as catalog.schema.table.
	ZerobusTableHeader        = "X-Zerobus-Table"
	ZerobusClientIDHeader     = "X-Zerobus-Client-ID"
	ZerobusClientSecretHeader = "X-Zerobus-Client-Secret"

	// RecommendedBufferSize is the recommended buffer size for streaming appends.
	RecommendedBufferSize = 1 << 20 // 1 MB
)

type QueryRequest struct {
	Query string `json:"query"`
	Args  []any  `json:"args"`
}

type QueryResponse struct {
	Rows  []map[string]any `json:"rows"`
	Error *string          `json:"error"`
}

type ExecuteStatement struct {
	Query string `json:"query"`
	Args  []any  `json:"args"`
}

type ExecuteRequest struct {
	Statements []ExecuteStatement `json:"statements"`
}

type ExecuteResponse struct {
	RowsAffectedCount int64   `json:"rowsAffected"`
	Error             *string `json:"error"`
}

func (r ExecuteResponse) LastInsertId() (int64, error) {
	return 0, nil
}

func (r ExecuteResponse) RowsAffected() (int64, error) {
	return r.RowsAffectedCount, nil
}

type RowMessage struct {
	Values []any `json:"rv"`
}

type RowMessageResult struct {
	Row RowMessage `json:"row"`
	// Err stops the append. Append returns it wrapped, so callers can match it with errors.Is or errors.As.
	Err error `json:"-"`
}

type ZerobusCheckResponse struct {
	Error *string `json:"error"`
}

type AppendResponse struct {
	// RowsAppended is the number of rows durably written on success (or replayed for an already-complete key).
	// On an error response it reports how many rows the server had processed before failing; because appends are
	// transactional those rows were rolled back and none are durable, so a retry of the same key starts clean.
	RowsAppended int64 `json:"rowsAppended"`
	// Replayed is true when an idempotency key had already completed successfully, so this
	// request performed no new writes and RowsAppended is the original request's row count.
	Replayed bool `json:"replayed"`
	// IdempotencyKey echoes the key used for this request, when one was provided.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	// Retryable reports whether the caller can safely resend the identical request (with the
	// same idempotency key). It is meaningful alongside Error: content errors are permanent
	// (false), while transport/draining/transient failures leave no committed rows and are true.
	// A successful response always leaves the key durably recorded, so it need not be retried.
	Retryable bool    `json:"retryable"`
	Error     *string `json:"error"`
}
