# Sealed Prometheus reader

`promreader` runs CarbonAPI's Prometheus HTTP frontend and a sealed go-carbon
reader in one process. It serves the Prometheus query, discovery and remote-read
routes. The separate `carbonapi` command supports Graphite and remote Prometheus
backends, including writable or live backends.

Build from the checkout with Go 1.26 or later:

```sh
cd cmd/promreader
make vendor
make build
./promreader -config reader.yaml -inproc-backend sealed.toml
```

The build uses the `promreader` tag to compile the Prometheus frontend without
the Graphite upstream adapters. The nested module pins the go-carbon reader,
while the CarbonAPI frontend comes from the same checkout.

```yaml
listen: '127.0.0.1:8080'
prometheus:
  allowed_tenants: [example.team]
  engine: strict
  query_timeout: 45s
  split_queries_by_interval: 0s
```

Set `engine` and `split_queries_by_interval` to the same values as the HTTP
frontend when switching transports. The example uses strict Mimir compatibility
with whole-query evaluation for direct querier requests.

Strict `promreader` keeps up to 1,024 parsed expressions with an 8 MiB
estimated memory budget. Each evaluation gets its own tree. To override
the budget, set both `prometheus.parse_cache.max_entries` and
`prometheus.parse_cache.max_bytes`. Set both to zero to disable reuse.

The public client sends `X-Scope-OrgID: example.team`. The optional `prefix`
applies to the Prometheus routes and to `GET /ready`. The frontend begins
listening after the backend has opened the inventory.

Use go-carbon's read-only TOML configuration. For a local inventory:

```toml
[whisper]
enabled = false
[tcp]
enabled = false
[udp]
enabled = false
[pickle]
enabled = false
[grpc]
enabled = false
[carbonlink]
enabled = false
[carbonserver]
enabled = true
listen = "127.0.0.1:0"

[v2]
enabled = true
prom-read-only = true
prom-parts-path = "/srv/metrics/sealed"
```

For an S3 inventory, omit `prom-parts-path` and configure the public go-carbon
`[v2.prom-parts-s3]` settings and manifest SHA-256 pins. The reader needs access
to the manifest and referenced objects. The backend listener must be on
loopback. An ephemeral port avoids reserving a fixed backend port.

Sample Select, range pushdown and XOR chunk reads can return rows directly to
the query engine. The frontend receives the evaluated grid, contributor runs
and source counts from the sealed listener before applying its query limits.
Label discovery and other requests that require wire handling use the
loopback backend. On SIGTERM or interrupt, the frontend drains its HTTP
server before stopping the inventory.
