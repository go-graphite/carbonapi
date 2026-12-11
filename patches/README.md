# Vendored dependencies

Run `GOFLAGS=-mod=mod go mod tidy` after changing module requirements or imports,
then run `make vendor` from the repository root. The target regenerates `vendor/`
from `go.mod` and `go.sum`, then applies the files listed in `patches/series` in
order.

If a vendored patch is needed, add it to this directory and list its filename
in `series`, one filename per line. Regenerate vendor with the same target.

| Patch | Upstream behavior and reason for the change | Check at upgrade |
| --- | --- | --- |
| `gorilla-handlers-compress-pool.patch` | Gorilla allocates a writer per encoded response. Reuse writers at the selected level and reset them away from the response before release. Encoding negotiation, headers and compressed bytes follow the original handler. | Compare the Graphite HTTP fixture against Gorilla v1.5.2. Remove when upstream supplies equivalent pooling. |
| `prometheus-parser-functions.patch` | The parser resolves functions from a process-wide registry. Accept a parser-specific immutable registry so the API can expose `holt_winters` through Prometheus's smoothing implementation and retain the other experimental gates. | Test both execution and formatting parsers. Remove when upstream supports scoped registration or callers have migrated the legacy name. |
| `prometheus-prompb-signed-zero.patch` | The generated `Sample` marshaller elides both zero signs as a protobuf default. Test the float bits so the generated encoder preserves `-0` in SAMPLES responses. CarbonAPI can use that encoder directly. | Test both sample and chunk responses. Remove when upstream generation preserves the sign. |
| `prometheus-promql-used-duplicates.patch` | Vector matching checks duplicates on the “one” side before seeing whether the other operand uses that group. Delay the check to a matched group, as Mimir 3.0.1 does. | Check both a join with unused duplicates and a conflicting match. |
| `prometheus-range-parallel.patch` | The evaluator computes an entire range serially. In `parallel` mode, eligible queries evaluate independent time slices over one immutable selection. Each slice preserves the per-step arithmetic order. Unsupported inputs, worker errors and ambiguous sample limits use serial evaluation. | Compare serial and parallel HTTP results and full-window backend requests. Check that the ordinary upstream evaluator still handles unsupported inputs and limits. |
| `prometheus-select-grid.patch` | The selector fetch interval does not encode the instant evaluation grid. Expose actual evaluation times, step and lookback, accounting for subquery alignment, `@` and offsets. Keep the upstream `Step` field intact. | Compare raw and grid-filtered samples through the evaluator. |
| `prometheus-select-windows.patch` | Matrix selectors also need the exact evaluation grid to describe the union of their open-left windows. Extend the proof to ordinary matrix selectors. The engine excludes anchored and smoothed selections. | Compare raw and window-filtered samples, including an excluded start-boundary sample. |
| `prometheus-mqe-parity.patch` | Request sorted selector metadata, support optional bulk expansion, derive aggregation groups from the last contributing input, use heap order for tied top/bottom-k, and emit the conflicting labels and timestamp for duplicate matches. These changes cover observable Mimir 3.0.1 query differences. | Compare tie selection, aggregate order and duplicate errors through both HTTP mounts. |
| `prometheus-strict-mqe.patch` | In strict mode, preserve complete intermediate series metadata for tied selections and set operations, defer unusable AND/UNLESS reads, and match the Mimir 3.0.1 float and histogram arithmetic. Unsupported expressions use the ordinary evaluation path before storage selection. Apply after `prometheus-mqe-parity.patch`. | Run the strict, default and fallback route differentials with their pinned reference captures. Remove when the evaluator supplies the strict behavior and the same-route differentials pass. |
| `prometheus-selector-demand.patch` | Align a subquery selector's lower read bound to the evaluation grid for a reader that supports aligned bounds. For disjoint literal-label OR operands, match the right-first demand order and preserve left-hand result precedence. | Check inclusive storage bounds, nested offsets, legacy requests and the first backend error. |
| `prometheus-match-order.patch` | Retain operand metadata for strict joins whose match groups may contain duplicates. Report the first conflicting pair with MQE's match labels. | Compare HTTP status and body for conflicting and unused duplicate groups. |
| `prometheus-series-conflicts.patch` | Resolve already-detected grouped float conflicts in output-series order, using the materialized operands. | Compare groups whose first conflicting steps differ. |
| `prometheus-subquery-and-join-metadata.patch` | Preserve strict instant subquery series order and use known one-to-one join headers to skip sample evaluation for disjoint matches. | Check exact output order and annotation bodies for empty and matching joins. |
| `prometheus-range-ordinals.patch` | Plan result slots for strict float ranges with unambiguous matches and unique output labels. Other ranges use timestamp-by-timestamp evaluation. | Compare against the same strict engine with the fast path disabled, including sample limits and special floats. |

The Prometheus patches apply to v0.314.0. Remove each engine compatibility
patch when the selected upstream version supplies the behavior and the same
route differentials pass. The query API uses the patches through normal parsing, query evaluation and
remote read. The grid and window hints are advisory. A reader may still return
the full interval.
