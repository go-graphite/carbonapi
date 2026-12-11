# HTTP envelope fixtures

The `envelopes-*.json` files record requests to a loopback Grafana Mimir 3.0.1
using filesystem storage. The direct profile starts the querier without a
query frontend. The frontend profile uses a 24-hour split interval. The
test sends the same forms and headers to the corresponding CarbonAPI routes.

The metrics have one name, `demo_temperature_celsius`, and two `room` label
values. The east room has readings 10 and 12.5 at Unix seconds 1000.010 and
1000.100. The west room has one reading of 8 at 1000.100. The test serves
the same input from the local promwire stub.

The limits profile uses a 10-minute maximum partial range and a one-series
fetch cap. The timeout profiles configure the stock querier engine with a
nanosecond deadline. The response-size fixture expands the padding marker to
10,300 characters to produce a worker response above the 100 MiB limit. The
full-size replay runs in the default suite. Short mode checks the cutoff and
413 JSON envelope with a compact result in `TestQueryResponseSizeBoundary`.

The test compares the response status, selected protocol headers, and each
decoded entity byte. The original compressed streams in `raw` record the encoder
output independently of the uncompressed HTTP entity.
