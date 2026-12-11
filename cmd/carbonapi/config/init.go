package config

import (
	"bytes"
	"expvar"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-graphite/carbonapi/util/pidfile"
	zipperConfig "github.com/go-graphite/carbonapi/zipper/config"

	"github.com/ansel1/merry"
	"github.com/lomik/zapwriter"
	"github.com/spf13/viper"
	"go.uber.org/zap"

	"github.com/go-graphite/carbonapi/cache"
	"github.com/go-graphite/carbonapi/expr/functions"
	"github.com/go-graphite/carbonapi/expr/functions/cairo/png"
	fconfig "github.com/go-graphite/carbonapi/expr/functions/config"
	"github.com/go-graphite/carbonapi/expr/helper"
	"github.com/go-graphite/carbonapi/expr/rewrite"
	tconfig "github.com/go-graphite/carbonapi/expr/types/config"
	"github.com/go-graphite/carbonapi/limiter"
	"github.com/go-graphite/carbonapi/pkg/parser"
	zipperTypes "github.com/go-graphite/carbonapi/zipper/types"
)

var graphTemplates map[string]png.PictureParams

func truncateTimeSlice(m map[time.Duration]time.Duration) ([]DurationTruncate, error) {
	s := make([]DurationTruncate, len(m))
	n := 0
	for k, v := range m {
		if v <= 0 || k < 0 {
			return nil, fmt.Errorf("invalid duration truncate: %v:%v", k, v)
		}
		s[n] = DurationTruncate{Duration: k, Truncate: v}
		n++
	}

	s = s[0:n]
	// sort in reverse order
	sort.Slice(s, func(i, j int) bool {
		return s[i].Duration > s[j].Duration
	})

	return s, nil
}

func SetUpConfig(logger *zap.Logger, BuildVersion string) {
	Config.ResponseCacheConfig.MemcachedServers = viper.GetStringSlice("cache.memcachedServers")
	Config.BackendCacheConfig.MemcachedServers = viper.GetStringSlice("backendCache.memcachedServers")
	if n := viper.GetString("logger.logger"); n != "" {
		Config.Logger[0].Logger = n
	}
	if n := viper.GetString("logger.file"); n != "" {
		Config.Logger[0].File = n
	}
	if n := viper.GetString("logger.level"); n != "" {
		Config.Logger[0].Level = n
	}
	if n := viper.GetString("logger.encoding"); n != "" {
		Config.Logger[0].Encoding = n
	}
	if n := viper.GetString("logger.encodingtime"); n != "" {
		Config.Logger[0].EncodingTime = n
	}
	if n := viper.GetString("logger.encodingduration"); n != "" {
		Config.Logger[0].EncodingDuration = n
	}
	err := zapwriter.ApplyConfig(Config.Logger)
	if err != nil {
		logger.Fatal("failed to initialize logger with requested configuration",
			zap.Any("configuration", Config.Logger),
			zap.Error(err),
		)
	}

	needStackTrace := false
	for _, l := range Config.Logger {
		if strings.ToLower(l.Level) == "debug" {
			needStackTrace = true
			break
		}
	}
	merry.SetStackCaptureEnabled(needStackTrace)

	if Config.GraphTemplates != "" {
		graphTemplates = make(map[string]png.PictureParams)
		graphTemplatesViper := viper.New()
		b, err := os.ReadFile(Config.GraphTemplates)
		if err != nil {
			logger.Fatal("error reading graphTemplates file",
				zap.String("graphTemplate_path", Config.GraphTemplates),
				zap.Error(err),
			)
		}

		if strings.HasSuffix(Config.GraphTemplates, ".toml") {
			logger.Info("will parse config as toml",
				zap.String("graphTemplate_path", Config.GraphTemplates),
			)
			graphTemplatesViper.SetConfigType("TOML")
		} else {
			logger.Info("will parse config as yaml",
				zap.String("graphTemplate_path", Config.GraphTemplates),
			)
			graphTemplatesViper.SetConfigType("YAML")
		}

		err = graphTemplatesViper.ReadConfig(bytes.NewBuffer(b))
		if err != nil {
			logger.Fatal("failed to parse config",
				zap.String("graphTemplate_path", Config.GraphTemplates),
				zap.Error(err),
			)
		}

		for k := range graphTemplatesViper.AllSettings() {
			// we need to explicitly copy	YDivisors and ColorList
			newStruct := png.DefaultParams
			newStruct.ColorList = nil
			newStruct.YDivisors = nil
			sub := graphTemplatesViper.Sub(k)
			err = sub.Unmarshal(&newStruct)
			if err != nil {
				logger.Error("failed to parse graphTemplates config, settings will be ignored",
					zap.String("graphTemplate_path", Config.GraphTemplates),
					zap.Error(err),
				)
			}
			if newStruct.ColorList == nil || len(newStruct.ColorList) == 0 {
				newStruct.ColorList = make([]string, len(png.DefaultParams.ColorList))
				copy(newStruct.ColorList, png.DefaultParams.ColorList)
			}
			if newStruct.YDivisors == nil || len(newStruct.YDivisors) == 0 {
				newStruct.YDivisors = make([]float64, len(png.DefaultParams.YDivisors))
				copy(newStruct.YDivisors, png.DefaultParams.YDivisors)
			}
			graphTemplates[k] = newStruct
		}

		// skipcq: CRT-P0006
		for name, params := range graphTemplates {
			png.SetTemplate(name, &params)
		}
	}

	if Config.DefaultColors != nil {
		for name, color := range Config.DefaultColors {
			err = png.SetColor(name, color)
			if err != nil {
				logger.Warn("invalid color specified and will be ignored",
					zap.String("reason", "color must be valid hex rgb or rbga value, e.x. '#c80032', 'c80032', 'c80032ff', etc."),
					zap.Error(err),
				)
			}
		}
	}

	if Config.FunctionsConfigs != nil {
		logger.Info("extra configuration for functions found",
			zap.Any("extra_config", Config.FunctionsConfigs),
		)
	} else {
		Config.FunctionsConfigs = make(map[string]string)
	}

	rewrite.New(Config.FunctionsConfigs)
	functions.New(Config.FunctionsConfigs)

	expvar.NewString("GoVersion").Set(runtime.Version())
	expvar.NewString("BuildVersion").Set(BuildVersion)
	expvar.Publish("config", Config)

	Config.Limiter = limiter.NewSimpleLimiter(Config.Concurency)

	Config.ResponseCache = createCache(logger, "cache", &Config.ResponseCacheConfig)
	Config.BackendCache = createCache(logger, "backendCache", &Config.BackendCacheConfig)

	if Config.TimezoneString != "" {
		fields := strings.Split(Config.TimezoneString, ",")

		if len(fields) != 2 {
			logger.Fatal("unexpected amount of fields in tz",
				zap.String("timezone_string", Config.TimezoneString),
				zap.Int("fields_got", len(fields)),
				zap.Int("fields_expected", 2),
			)
		}

		offs, err := strconv.Atoi(fields[1])
		if err != nil {
			logger.Fatal("unable to parse seconds",
				zap.String("field[1]", fields[1]),
				zap.Error(err),
			)
		}

		Config.DefaultTimeZone = time.FixedZone(fields[0], offs)
		logger.Info("using fixed timezone",
			zap.String("timezone", Config.DefaultTimeZone.String()),
			zap.Int("offset", offs),
		)
	}

	if len(Config.UnicodeRangeTables) != 0 {
		if strings.ToLower(Config.UnicodeRangeTables[0]) == "all" {
			for _, t := range unicode.Scripts {
				parser.RangeTables = append(parser.RangeTables, t)
			}
		} else {
			for _, stringRange := range Config.UnicodeRangeTables {
				t, ok := unicode.Scripts[stringRange]
				if !ok {
					supportedTables := make([]string, 0)
					for tt := range unicode.Scripts {
						supportedTables = append(supportedTables, tt)
					}
					logger.Fatal("unknown unicode table",
						zap.String("specified_table", stringRange),
						zap.Strings("supported_tables", supportedTables),
						zap.String("more_info", "you need to specify the table, by it's alias in unicode"+
							" 10.0.0, see https://golang.org/src/unicode/tables.go?#L3437"),
					)
				}
				parser.RangeTables = append(parser.RangeTables, t)
			}
		}
	} else {
		parser.RangeTables = append(parser.RangeTables, unicode.Latin)
	}

	if Config.Cpus != 0 {
		runtime.GOMAXPROCS(Config.Cpus)
	}

	if Config.PidFile != "" {
		err := pidfile.WritePidFile(Config.PidFile)
		if err != nil {
			logger.Fatal("error when writing pidfile",
				zap.Error(err),
			)
		}
	}

	helper.ExtrapolatePoints = Config.ExtrapolateExperiment
	if Config.ExtrapolateExperiment {
		logger.Warn("extraploation experiment is enabled",
			zap.String("reason", "this feature is highly experimental and untested"),
		)
	}

	tconfig.Config.NudgeStartTimeOnAggregation = Config.NudgeStartTimeOnAggregation
	tconfig.Config.UseBucketsHighestTimestampOnAggregation = Config.UseBucketsHighestTimestampOnAggregation

	if Config.Listen != "" {
		listeners := make(map[string]struct{})
		for _, l := range Config.Listeners {
			listeners[l.Address] = struct{}{}
		}
		if _, ok := listeners[Config.Listen]; !ok {
			Config.Listeners = append(Config.Listeners, Listener{
				Address: Config.Listen,
			})
		}
	}

	if len(Config.Listeners) == 0 {
		Config.Listeners = append(Config.Listeners, Listener{Address: "127.0.0.1:8081"})
	}

	for _, define := range Config.Define {
		if define.Name == "" {
			logger.Fatal("empty define name")
		}
		err := parser.Define(define.Name, define.Template)
		if err != nil {
			logger.Fatal("unable to compile define template",
				zap.Error(err),
				zap.String("template", define.Template),
			)
		}
	}
}

func createCache(logger *zap.Logger, cacheName string, cacheConfig *CacheConfig) cache.BytesCache {
	if cacheConfig.DefaultTimeoutSec <= 0 && cacheConfig.ShortTimeoutSec <= 0 {
		return cache.NullCache{}
	}
	if cacheConfig.ShortTimeoutSec < 0 || cacheConfig.DefaultTimeoutSec == cacheConfig.ShortTimeoutSec {
		// broken value or short timeout not need due to equal
		cacheConfig.ShortTimeoutSec = 0
	}
	if cacheConfig.DefaultTimeoutSec < cacheConfig.ShortTimeoutSec {
		cacheConfig.DefaultTimeoutSec = cacheConfig.ShortTimeoutSec
	}
	if cacheConfig.ShortDuration == 0 {
		cacheConfig.ShortDuration = 3 * time.Hour
	}
	if cacheConfig.ShortUntilOffsetSec == 0 {
		cacheConfig.ShortUntilOffsetSec = 120
	}

	switch cacheConfig.Type {
	case "memcache":
		if len(cacheConfig.MemcachedServers) == 0 {
			logger.Fatal(cacheName + ": memcache cache requested but no memcache servers provided")
		}

		logger.Info(cacheName+": memcached configured",
			zap.Strings("servers", cacheConfig.MemcachedServers),
		)
		return cache.NewMemcached("capi-"+cacheName, cacheConfig.MemcachedServers...)
	case "mem":
		logger.Info(cacheName + ": in-memory cache configured")
		return cache.NewExpireCache(uint64(cacheConfig.Size * 1024 * 1024))
	case "null":
		// defaults
		return cache.NullCache{}
	default:
		logger.Error(cacheName+": unknown cache type",
			zap.String("cache_type", cacheConfig.Type),
			zap.Strings("known_cache_types", []string{"null", "mem", "memcache"}),
		)
		return nil
	}
}

func SetUpViper(logger *zap.Logger, configPath *string, exactConfig bool, viperPrefix string) {
	if *configPath != "" {
		b, err := os.ReadFile(*configPath)
		if err != nil {
			logger.Fatal("error reading config file",
				zap.String("config_path", *configPath),
				zap.Error(err),
			)
		}

		if strings.HasSuffix(*configPath, ".toml") {
			logger.Info("will parse config as toml",
				zap.String("config_file", *configPath),
			)
			viper.SetConfigType("TOML")
		} else {
			logger.Info("will parse config as yaml",
				zap.String("config_file", *configPath),
			)
			viper.SetConfigType("YAML")
		}
		err = viper.ReadConfig(bytes.NewBuffer(b))
		if err != nil {
			logger.Fatal("failed to parse config",
				zap.String("config_path", *configPath),
				zap.Error(err),
			)
		}
	}

	if viperPrefix != "" {
		viper.SetEnvPrefix(viperPrefix)
	}
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	_ = viper.BindEnv("tz", "carbonapi_tz")
	viper.SetDefault("prometheus.enabled", false)
	viper.SetDefault("prometheus.split_queries_by_interval", time.Duration(0))
	viper.SetDefault("prometheus.max_query_lookback", time.Duration(0))
	viper.SetDefault("prometheus.max_series_query_limit", 0)
	viper.SetDefault("prometheus.tenant_federation_max_tenants", 0)
	viper.SetDefault("listeners", []Listener{})
	viper.SetDefault("concurency", 20)
	viper.SetDefault("cache.type", "mem")
	viper.SetDefault("cache.size_mb", 0)
	viper.SetDefault("cache.defaultTimeoutSec", 60)
	viper.SetDefault("cache.memcachedServers", []string{})
	viper.SetDefault("cpus", 0)
	viper.SetDefault("tz", "")
	viper.SetDefault("sendGlobsAsIs", nil)
	viper.SetDefault("alwaysSendGlobsAsIs", nil)
	viper.SetDefault("extractTagsFromArgs", false)
	viper.SetDefault("maxBatchSize", 100)
	viper.SetDefault("graphite.host", "")
	viper.SetDefault("graphite.interval", "60s")
	viper.SetDefault("graphite.prefix", "carbon.api")
	viper.SetDefault("graphite.pattern", "{prefix}.{fqdn}")
	viper.SetDefault("idleConnections", 10)
	viper.SetDefault("pidFile", "")
	viper.SetDefault("upstreams.internalRoutingCache", "600s")
	viper.SetDefault("upstreams.buckets", 10)
	viper.SetDefault("upstreams.sumBuckets", false)
	viper.SetDefault("upstreams.bucketsWidth", []int64{})
	viper.SetDefault("upstreams.bucketsLabels", []string{})
	viper.SetDefault("upstreams.slowLogThreshold", "1s")
	viper.SetDefault("upstreams.timeouts.find", "2s")
	viper.SetDefault("upstreams.timeouts.render", "10s")
	viper.SetDefault("upstreams.timeouts.connect", "200ms")
	viper.SetDefault("upstreams.concurrencyLimitPerServer", 0)
	viper.SetDefault("upstreams.keepAliveInterval", "30s")
	viper.SetDefault("upstreams.maxIdleConnsPerHost", 100)
	viper.SetDefault("upstreams.scaleToCommonStep", true)
	viper.SetDefault("graphite09compat", false)
	viper.SetDefault("expireDelaySec", 600)
	viper.SetDefault("useCachingDNSResolver", false)
	viper.SetDefault("logger", map[string]string{})
	viper.SetDefault("combineMultipleTargetsInOne", false)
	viper.SetDefault("nudgeStartTimeOnAggregation", false)
	viper.SetDefault("useBucketsHighestTimestampOnAggregation", false)

	viper.AutomaticEnv()

	var err error
	if exactConfig {
		err = viper.UnmarshalExact(&Config)
	} else {
		err = viper.Unmarshal(&Config)
	}

	if err != nil {
		logger.Fatal("failed to parse config",
			zap.Error(err),
		)
	}

	if err := Config.Prometheus.Validate(); err != nil {
		logger.Fatal("invalid Prometheus configuration", zap.Error(err))
	}

	fconfig.Config.ExtractTagsFromArgs = Config.ExtractTagsFromArgs
	fconfig.Config.DefaultTimeZone = Config.DefaultTimeZone
}

func SetUpConfigUpstreams(logger *zap.Logger) {
	if Config.Zipper != "" {
		logger.Warn("found legacy 'zipper' option, will use it instead of any 'upstreams' specified. This will be removed in future versions!")

		Config.Upstreams.Backends = []string{Config.Zipper}
		Config.Upstreams.ConcurrencyLimitPerServer = Config.Concurency
		Config.Upstreams.MaxIdleConnsPerHost = Config.IdleConnections
		Config.Upstreams.MaxBatchSize = &Config.MaxBatchSize
		Config.Upstreams.KeepAliveInterval = 10 * time.Second
		Config.Upstreams.SlowLogThreshold = 1 * time.Second
		// To emulate previous behavior
		Config.Upstreams.Timeouts = zipperTypes.Timeouts{
			Connect: 1 * time.Second,
			Render:  600 * time.Second,
			Find:    600 * time.Second,
		}
		Config.Upstreams.ScaleToCommonStep = true
	}
	if len(Config.Upstreams.Backends) == 0 && len(Config.Upstreams.BackendsV2.Backends) == 0 {
		logger.Fatal("no backends specified for upstreams!")
	}

	oldStyleGlobsUsed := false
	alwaysSendGlobs := false
	sendGlobs := false
	if Config.AlwaysSendGlobsAsIs != nil {
		alwaysSendGlobs = *Config.AlwaysSendGlobsAsIs
		oldStyleGlobsUsed = true
	}

	if Config.SendGlobsAsIs != nil {
		alwaysSendGlobs = *Config.SendGlobsAsIs
		oldStyleGlobsUsed = true
	}

	if oldStyleGlobsUsed {
		if alwaysSendGlobs {
			Config.Upstreams.FallbackMaxBatchSize = 0
		} else if sendGlobs {
			Config.Upstreams.FallbackMaxBatchSize = Config.MaxBatchSize
		} else {
			Config.Upstreams.FallbackMaxBatchSize = 1
		}
	} else {
		Config.Upstreams.FallbackMaxBatchSize = Config.MaxBatchSize
	}

	Config.Upstreams = *zipperConfig.SanitizeConfig(logger, Config.Upstreams)

	if Config.Buckets != 10 {
		logger.Warn("`buckets` config option was moved to `upstreams` section, this will be removed in future releases, please migrate your configuration")
		Config.Upstreams.Buckets = Config.Buckets
	}

	var err error
	Config.TruncateTime, err = truncateTimeSlice(Config.TruncateTimeMap)
	if err != nil {
		logger.Warn("`truncateTime` config option is invalid", zap.Error(err))
	}
}
