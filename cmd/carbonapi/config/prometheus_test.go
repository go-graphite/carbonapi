package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-graphite/carbonapi/promapi"
	"github.com/spf13/viper"
	"go.uber.org/zap"
)

func TestPrometheusConfig(t *testing.T) {
	original := Config
	t.Cleanup(func() {
		Config = original
		viper.Reset()
	})

	empty := ""
	SetUpViper(zap.NewNop(), &empty, true, "CARBONAPI_TEST")
	if Config.Prometheus.Enabled || Config.Prometheus.SplitQueriesByInterval != 0 || Config.Prometheus.Discovery != (promapi.DiscoveryOptions{}) ||
		Config.Prometheus.QueryLimits != (promapi.QueryLimits{}) || Config.Prometheus.Frontend != (promapi.FrontendOptions{}) {
		t.Fatal("unexpected default Prometheus settings")
	}

	Config.Prometheus.Backends = []string{"https://store.example.org"}
	if strings.Contains(Config.String(), `"Prometheus"`) {
		t.Fatal("disabled endpoint changed the serialized classic configuration")
	}

	path := filepath.Join(t.TempDir(), "carbonapi.yaml")
	data := []byte(`prometheus:
  enabled: true
  backends: ['https://store.example.org']
  allowed_tenants: ['demo']
  split_queries_by_interval: 6h
  engine: parallel
  max_query_lookback: 720h
  max_series_query_limit: 100
  tenant_federation_max_tenants: 2
  query_timeout: 30s
  max_samples_per_query: 1000
  max_fetched_series_per_query: 50
  max_points_per_query: 200
  max_query_length: 2h
  max_total_query_length: 4h
  max_partial_query_length: 1h
  max_query_expression_size_bytes: 4096
  cardinality_analysis_enabled: true
  cardinality_analysis_max_results: 50
  label_values_max_cardinality_label_names_per_request: 10
  label_names_and_values_results_max_size_bytes: 2048
  active_series_results_max_size_bytes: 4096
  build_info:
    application: 'Example'
    version: '1.2.3'
    features:
      federated_rules: 'false'
  admission:
    max_concurrent_queries: 16
    max_concurrent_queries_per_tenant: 4
    max_queued_queries: 64
    max_queued_queries_per_tenant: 16
  coalesce:
    max_inflight: 16
    max_response_bytes: 65536
  parse_cache:
    max_entries: 128
    max_bytes: 1048576
  results_cache:
    max_size_bytes: 268435456
    freshness: 10m
    ttl: 30m
    min_points: 10
`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	SetUpViper(zap.NewNop(), &path, true, "CARBONAPI_TEST")
	want := PrometheusConfig{
		Enabled: true, Backends: []string{"https://store.example.org"}, AllowedTenants: []string{"demo"}, SplitQueriesByInterval: 6 * time.Hour,
		Discovery: promapi.DiscoveryOptions{MaxQueryLookback: 720 * time.Hour, MaxSeriesQueryLimit: 100, TenantFederationMaxTenants: 2},
		QueryLimits: promapi.QueryLimits{
			MaxExpressionBytes: 4096, Timeout: 30 * time.Second, MaxSamples: 1000, MaxFetchedSeries: 50, MaxPoints: 200,
			MaxLength: 2 * time.Hour, MaxTotalLength: 4 * time.Hour, MaxPartialLength: time.Hour,
		},
		Frontend: promapi.FrontendOptions{
			Engine: "parallel",
			Cardinality: promapi.CardinalityOptions{
				Enabled: true, MaxResults: 50, MaxLabelNames: 10, MaxLabelResultsBytes: 2048, MaxActiveSeriesBytes: 4096,
			},
			BuildInfo: promapi.BuildInfo{
				Application: "Example", Version: "1.2.3", Features: promapi.BuildInfoFeatures{FederatedRules: "false"},
			},
			Admission: promapi.AdmissionOptions{
				MaxConcurrentQueries: 16, MaxConcurrentQueriesPerTenant: 4, MaxQueuedQueries: 64, MaxQueuedQueriesPerTenant: 16,
			},
			Coalesce:   promapi.CoalesceOptions{MaxInflight: 16, MaxResponseBytes: 65536},
			ParseCache: promapi.ParseCacheOptions{MaxEntries: 128, MaxBytes: 1048576},
			ResultsCache: promapi.ResultsCacheOptions{
				MaxSizeBytes: 268435456, Freshness: 10 * time.Minute, TTL: 30 * time.Minute, MinPoints: 10,
			},
		},
	}
	if !reflect.DeepEqual(Config.Prometheus, want) {
		t.Errorf("decoded config %+v, want %+v", Config.Prometheus, want)
	}
}

func TestPrometheusStrictEngineConfig(t *testing.T) {
	original := Config
	t.Cleanup(func() {
		Config = original
		viper.Reset()
	})

	path := filepath.Join(t.TempDir(), "carbonapi.yaml")
	data := []byte(`prometheus:
  enabled: true
  engine: strict
  max_estimated_memory_consumption_per_query: 134217728
  backends: ['https://store.example.org']
  allowed_tenants: ['demo']
`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	SetUpViper(zap.NewNop(), &path, true, "CARBONAPI_TEST")
	if !Config.Prometheus.Enabled || Config.Prometheus.Frontend.Engine != "strict" ||
		Config.Prometheus.QueryLimits.MaxEstimatedMemoryConsumptionPerQuery != 134217728 {
		t.Fatalf("unexpected Prometheus config %+v", Config.Prometheus)
	}
	if err := Config.Prometheus.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestPrometheusConfigRequiresExplicitScope(t *testing.T) {
	backend := "https://store.example.org/metrics"
	for _, tc := range []struct {
		name     string
		backends []string
		tenants  []string
	}{
		{"missing backends", nil, []string{"demo"}},
		{"missing tenants", []string{backend}, nil},
		{"duplicate backend", []string{backend, backend + "/"}, []string{"demo"}},
		{"credentials", []string{"https://user:pass@store.example.org"}, []string{"demo"}},
		{"unsupported URL", []string{"file:///store"}, []string{"demo"}},
		{"query string", []string{backend + "?ignore=1"}, []string{"demo"}},
		{"fragment", []string{backend + "#"}, []string{"demo"}},
		{"federated ID", []string{backend}, []string{"demo|other"}},
		{"relative ID", []string{backend}, []string{".."}},
		{"blank ID", []string{backend}, []string{" "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := PrometheusConfig{Enabled: true, Backends: tc.backends, AllowedTenants: tc.tenants}
			if err := c.Validate(); err == nil {
				t.Fatal("enabled invalid config accepted")
			}
			c.Enabled = false
			if err := c.Validate(); err != nil {
				t.Fatalf("disabled config affected startup: %v", err)
			}
		})
	}
}

func TestPrometheusSplitInterval(t *testing.T) {
	cfg := PrometheusConfig{
		Enabled: true, Backends: []string{"https://store.example.org"}, AllowedTenants: []string{"demo"},
	}
	for _, interval := range []time.Duration{0, time.Millisecond, 24 * time.Hour} {
		cfg.SplitQueriesByInterval = interval
		if err := cfg.Validate(); err != nil {
			t.Errorf("valid interval %v rejected: %v", interval, err)
		}
	}
	for _, interval := range []time.Duration{-time.Second, time.Microsecond, 1500 * time.Microsecond} {
		cfg.SplitQueriesByInterval = interval
		if err := cfg.Validate(); err == nil {
			t.Errorf("invalid interval %v accepted", interval)
		}
	}
}

func TestPrometheusDiscoverySettings(t *testing.T) {
	cfg := PrometheusConfig{Enabled: true, Backends: []string{"https://store.example.org"}, AllowedTenants: []string{"demo"}}
	for _, opts := range []promapi.DiscoveryOptions{
		{MaxQueryLookback: -time.Hour}, {MaxQueryLookback: time.Microsecond},
		{MaxSeriesQueryLimit: -1}, {TenantFederationMaxTenants: -1},
	} {
		cfg.Discovery = opts
		if err := cfg.Validate(); err == nil {
			t.Errorf("accepted invalid discovery options %+v", opts)
		}
	}
}

func TestPrometheusFrontendBudgetValidation(t *testing.T) {
	cfg := PrometheusConfig{
		Enabled: true, Backends: []string{"https://store.example.org"}, AllowedTenants: []string{"demo"},
	}
	for name, opt := range map[string]promapi.FrontendOptions{
		"negative workers":               {Admission: promapi.AdmissionOptions{MaxConcurrentQueries: -1}},
		"unbounded workers with a queue": {Admission: promapi.AdmissionOptions{MaxQueuedQueries: 1}},
		"tenant queue above process queue": {Admission: promapi.AdmissionOptions{
			MaxConcurrentQueries: 1, MaxQueuedQueries: 1, MaxQueuedQueriesPerTenant: 2,
		}},
		"unknown engine":                {Engine: "unknown"},
		"missing coalescing byte cap":   {Coalesce: promapi.CoalesceOptions{MaxInflight: 1}},
		"missing parse cache entry cap": {ParseCache: promapi.ParseCacheOptions{MaxBytes: 1}},
		"negative results cache size":   {ResultsCache: promapi.ResultsCacheOptions{MaxSizeBytes: -1}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.Frontend = opt
			if err := cfg.Validate(); err == nil {
				t.Fatal("accepted invalid frontend settings")
			}
		})
	}
	cfg.Frontend = promapi.FrontendOptions{}
	cfg.QueryLimits.MaxExpressionBytes = -1
	if err := cfg.Validate(); err == nil {
		t.Fatal("accepted a negative expression size limit")
	}
}
