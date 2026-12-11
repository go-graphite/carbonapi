The sealed inventory contains the artificial TSDB data from go-carbon's
`internal/prompart/convert_test.go` import fixture. Its block ID is the constant
numeric ID 1. The source defines the alpha, beta and gamma series, including
signed zero, NaN, infinity, a stale marker and tombstoned samples.

Regenerate the inventory at the go-carbon revision in this module's go.mod.
In a temporary test in go-carbon's prompart package, call
`ImportBatch(t.Context(), BatchImportOptions{Source: importFixture(t),
Root: output, Tenant: testTenant, BatchSeries: DefaultBatchSeries,
PartBytes: DefaultPartBytes})`. Copy the resulting `prometheus` directory here.
