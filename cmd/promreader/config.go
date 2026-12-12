package main

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/go-graphite/carbonapi/promapi"
	"github.com/go-graphite/go-carbon/carbon"
	"github.com/go-viper/mapstructure/v2"
	"go.yaml.in/yaml/v3"
)

type readerConfig struct {
	Listen     string
	Prefix     string
	Prometheus struct {
		AllowedTenants           []string      `mapstructure:"allowed_tenants"`
		SplitQueriesByInterval   time.Duration `mapstructure:"split_queries_by_interval"`
		promapi.DiscoveryOptions `mapstructure:",squash"`
		promapi.QueryLimits      `mapstructure:",squash"`
		promapi.FrontendOptions  `mapstructure:",squash"`
	}
}

func loadConfig(filename string) (readerConfig, error) {
	var cfg readerConfig
	file, err := os.Open(filename)
	if err != nil {
		return cfg, err
	}
	defer file.Close()

	input := yaml.NewDecoder(file)
	var values map[string]any
	if err := input.Decode(&values); err != nil {
		return cfg, fmt.Errorf("decode reader config: %w", err)
	}
	if err := input.Decode(new(any)); err != io.EOF {
		return cfg, errors.New("reader config requires a single YAML document")
	}
	var metadata mapstructure.Metadata
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		Result:      &cfg,
		ErrorUnused: true,
		Metadata:    &metadata,
		DecodeHook:  mapstructure.StringToTimeDurationHookFunc(),
	})
	if err != nil {
		return cfg, err
	}
	if err := decoder.Decode(values); err != nil {
		return cfg, fmt.Errorf("decode reader config: %w", err)
	}
	if cfg.Listen == "" {
		return cfg, errors.New("listen is required")
	}
	if p := cfg.Prefix; p != "" && (p == "/" || p[0] != '/' || path.Clean(p) != p || strings.ContainsAny(p, "{}% \t\r\n")) {
		return cfg, errors.New("prefix must be a clean absolute path without a trailing slash")
	}
	p := &cfg.Prometheus
	if p.Engine == "strict" && slices.Contains(metadata.Unset, "Prometheus.parse_cache") {
		p.ParseCache = promapi.ParseCacheOptions{MaxEntries: 1024, MaxBytes: 8 << 20}
	}
	if p.SplitQueriesByInterval < 0 || p.SplitQueriesByInterval%time.Millisecond != 0 {
		return cfg, errors.New("prometheus.split_queries_by_interval must be zero or a positive whole number of milliseconds")
	}
	if err := errors.Join(p.DiscoveryOptions.Validate(), p.QueryLimits.Validate(), p.FrontendOptions.Validate()); err != nil {
		return cfg, err
	}
	return cfg, promapi.ValidateAllowedTenants(p.AllowedTenants)
}

func sealedBackend(filename string) (*carbon.App, error) {
	app := carbon.New(filename)
	if err := app.ParseConfig(); err != nil {
		return nil, fmt.Errorf("load sealed backend: %w", err)
	}
	v2 := app.Config.V2
	if v2 == nil || !v2.Enabled || !v2.PromReadOnly || v2.PromHistory != nil {
		return nil, errors.New("backend requires an explicit sealed v2 inventory with prom-read-only enabled")
	}
	addr, err := netip.ParseAddrPort(app.Config.Carbonserver.Listen)
	if err != nil || !addr.Addr().IsLoopback() {
		return nil, fmt.Errorf("carbonserver listen address must be loopback: %q", app.Config.Carbonserver.Listen)
	}
	return app, nil
}
