package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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
	if Config.Prometheus.Enabled {
		t.Fatal("Prometheus endpoint enabled by default")
	}

	Config.Prometheus.Backends = []string{"https://store.example.org"}
	if strings.Contains(Config.String(), `"Prometheus"`) {
		t.Fatal("disabled endpoint changed the serialized classic configuration")
	}

	path := filepath.Join(t.TempDir(), "carbonapi.yaml")
	data := []byte("prometheus:\n  enabled: true\n  backends: ['https://store.example.org']\n  allowed_tenants: ['demo']\n")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	SetUpViper(zap.NewNop(), &path, true, "CARBONAPI_TEST")
	want := PrometheusConfig{Enabled: true, Backends: []string{"https://store.example.org"}, AllowedTenants: []string{"demo"}}
	if !reflect.DeepEqual(Config.Prometheus, want) {
		t.Errorf("decoded config %+v, want %+v", Config.Prometheus, want)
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
