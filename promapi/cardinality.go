package promapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	jsoniter "github.com/json-iterator/go"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
)

type cardinalityRow struct {
	Labels           labels.Labels `json:"labels"`
	Active           bool          `json:"active"`
	HistogramBuckets *int          `json:"histogram_buckets"`
	Compacted        bool          `json:"compacted"`
}

type cardinalityMode string

const (
	cardinalityInMemory    cardinalityMode = "inmemory"
	cardinalityActive      cardinalityMode = "active"
	cardinalityCombined    cardinalityMode = "combined"
	cardinalitySizeDefault                 = 400 << 20
)

// CardinalityOptions enables head cardinality analysis and bounds its results.
type CardinalityOptions struct {
	Enabled              bool `mapstructure:"cardinality_analysis_enabled"`
	MaxResults           int  `mapstructure:"cardinality_analysis_max_results"`
	MaxLabelNames        int  `mapstructure:"label_values_max_cardinality_label_names_per_request"`
	MaxLabelResultsBytes int  `mapstructure:"label_names_and_values_results_max_size_bytes"`
	MaxActiveSeriesBytes int  `mapstructure:"active_series_results_max_size_bytes"`
}

func (o CardinalityOptions) Validate() error {
	if o.MaxResults < 0 || o.MaxLabelNames < 0 || o.MaxLabelResultsBytes < 0 || o.MaxActiveSeriesBytes < 0 {
		return errors.New("Prometheus cardinality limits must be non-negative")
	}
	return nil
}

func (o CardinalityOptions) defaults() CardinalityOptions {
	if o.MaxResults == 0 {
		o.MaxResults = 500
	}
	if o.MaxLabelNames == 0 {
		o.MaxLabelNames = 100
	}
	if o.MaxLabelResultsBytes == 0 {
		o.MaxLabelResultsBytes = cardinalitySizeDefault
	}
	if o.MaxActiveSeriesBytes == 0 {
		o.MaxActiveSeriesBytes = cardinalitySizeDefault
	}
	return o
}

func cardinalityModeFor(active bool) cardinalityMode {
	if active {
		return cardinalityActive
	}
	return cardinalityInMemory
}

type cardinalityRequest struct {
	matchers []*labels.Matcher
	names    map[string]int // A repeated label name increases its series counts.
	limit    int
	active   bool
}

func parseCardinality(values url.Values, endpoint string, maxLimit int) (cardinalityRequest, error) {
	req := cardinalityRequest{limit: 20}
	labelEndpoint := endpoint == "label_names" || endpoint == "label_values"
	if endpoint == "label_values" {
		names := values["label_names[]"]
		if len(names) == 0 {
			return req, errors.New("'label_names[]' param is required")
		}
		req.names = make(map[string]int, len(names))
		for _, name := range names {
			if !model.UTF8Validation.IsValidLabelName(name) {
				return req, fmt.Errorf("invalid 'label_names' param '%s'", name)
			}
			req.names[name]++
		}
	}
	selector := values["selector"]
	switch len(selector) {
	case 0:
		if !labelEndpoint {
			return req, errors.New("missing 'selector' parameter")
		}
	case 1:
		var err error
		req.matchers, err = discoveryParser.ParseMetricSelector(selector[0])
		if err != nil {
			return req, fmt.Errorf("failed to parse selector: %w", err)
		}
	default:
		return req, errors.New("multiple 'selector' params are not allowed")
	}
	if !labelEndpoint {
		req.active = true
		return req, nil
	}
	limit := values["limit"]
	switch len(limit) {
	case 0:
	case 1:
		n, err := strconv.Atoi(limit[0])
		if err != nil {
			return req, err
		}
		switch {
		case n < 0:
			return req, errors.New("'limit' param cannot be less than '0'")
		case n > maxLimit:
			return req, fmt.Errorf("'limit' param cannot be greater than '%d'", maxLimit)
		}
		req.limit = n
	default:
		return req, errors.New("multiple 'limit' params are not allowed")
	}
	if method := values["count_method"]; len(method) != 0 {
		switch method[0] {
		case "active":
			req.active = true
		case "inmemory":
		default:
			return req, fmt.Errorf("invalid 'count_method' param '%s'. valid options are: [active,inmemory]", method[0])
		}
	}
	return req, nil
}

func (a *API) cardinalityHandler(endpoint string, frontend bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !prometheusMethod(w, r, false) {
			return
		}
		writeFrontendResponse(w, r, func(w http.ResponseWriter, r *http.Request) {
			a.cardinality(w, r, endpoint, frontend)
		})
	}
}

func (a *API) cardinality(w http.ResponseWriter, r *http.Request, endpoint string, frontend bool) {
	tenant, ok := a.controlTenant(w, r)
	if !ok {
		return
	}
	options := a.cardinalityOptions
	labelEndpoint := endpoint == "label_names" || endpoint == "label_values"
	if !options.Enabled && !(frontend && labelEndpoint) {
		cardinalityDisabled(w, tenant)
		return
	}
	if err := parseBoundedForm(w, r); err != nil {
		writeCardinalityParamError(w, err, frontend)
		return
	}
	req, err := parseCardinality(r.Form, endpoint, options.MaxResults)
	if err != nil {
		writeCardinalityParamError(w, err, frontend && labelEndpoint)
		return
	}
	if !options.Enabled {
		cardinalityDisabled(w, tenant)
		return
	}
	if n := len(r.Form["label_names[]"]); endpoint == "label_values" && n > options.MaxLabelNames {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, "label values cardinality request label names limit (limit: %d actual: %d) exceeded", options.MaxLabelNames, n)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), a.limits.Timeout)
	defer cancel()
	release, ok := a.admit(w, ctx, tenant, false)
	if !ok {
		return
	}
	defer release()
	var data any
	switch endpoint {
	case "label_names":
		data, err = a.labelNameCounts(ctx, tenant, req, options.MaxLabelResultsBytes)
	case "label_values":
		data, err = a.labelValueCounts(ctx, tenant, req)
	default:
		data, err = a.activeCounts(ctx, tenant, req, endpoint == "active_native_histogram_metrics", options.MaxActiveSeriesBytes)
	}
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errCardinalityTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, err.Error(), status)
		return
	}
	body, err := marshalCardinality(data)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func writeCardinalityParamError(w http.ResponseWriter, err error, frontend bool) {
	if frontend {
		writeError(w, http.StatusBadRequest, "bad_data", err)
	} else {
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}

func marshalCardinality(data any) ([]byte, error) {
	active, ok := data.(cardinalityData[labels.Labels])
	if !ok {
		return json.Marshal(data)
	}
	stream := jsoniter.NewStream(jsoniter.ConfigCompatibleWithStandardLibrary, nil, 512)
	stream.WriteRaw(`{"data":[`)
	for i, ls := range active.Data {
		if i != 0 {
			stream.WriteMore()
		}
		writeLabelSet(stream, ls)
	}
	stream.WriteRaw("]}")
	return stream.Buffer(), stream.Error
}

func cardinalityDisabled(w http.ResponseWriter, tenant string) {
	http.Error(w, "cardinality analysis is disabled for the tenant: "+tenant, http.StatusBadRequest)
}

func matchesCardinality(ls labels.Labels, ms []*labels.Matcher) bool {
	for _, m := range ms {
		if !m.Matches(ls.Get(m.Name)) {
			return false
		}
	}
	return true
}

type labelNameCount struct {
	Name  string `json:"label_name"`
	Count int    `json:"label_values_count"`
}

type labelNameCounts struct {
	Total       int              `json:"label_values_count_total"`
	Names       int              `json:"label_names_count"`
	Cardinality []labelNameCount `json:"cardinality"`
}

func (a *API) labelNameCounts(ctx context.Context, tenant string, req cardinalityRequest, maxBytes int) (labelNameCounts, error) {
	values := make(map[string]map[string]struct{})
	var size int
	add := func(l labels.Label) error {
		set := values[l.Name]
		if set == nil {
			set = make(map[string]struct{})
			values[l.Name] = set
			size += len(l.Name)
		}
		if _, ok := set[l.Value]; !ok {
			size += len(l.Value)
			if size > maxBytes {
				return fmt.Errorf("size of distinct label names and values is greater than %d bytes", maxBytes)
			}
			set[l.Value] = struct{}{}
		}
		return nil
	}
	err := a.eachCardinalityBackend(func(b backend) error {
		// With a selector, a value can be in the matching head and active on a
		// different series in the same backend. Union only after that intersection.
		if req.active && len(req.matchers) != 0 {
			const selected, active = 1, 2
			pairs := make(map[labels.Label]uint8)
			err := b.cardinalityRows(ctx, tenant, cardinalityCombined, func(row cardinalityRow) error {
				var flags uint8
				if matchesCardinality(row.Labels, req.matchers) {
					flags |= selected
				}
				if row.Active {
					flags |= active
				}
				if flags != 0 {
					row.Labels.Range(func(l labels.Label) { pairs[l] |= flags })
				}
				return nil
			})
			if err != nil {
				return err
			}
			for l, flags := range pairs {
				if flags == selected|active {
					if err := add(l); err != nil {
						return err
					}
				}
			}
			return nil
		}
		return b.cardinalityRows(ctx, tenant, cardinalityModeFor(req.active), func(row cardinalityRow) error {
			if !row.Compacted && matchesCardinality(row.Labels, req.matchers) {
				return row.Labels.Validate(add)
			}
			return nil
		})
	})
	if err != nil {
		return labelNameCounts{}, err
	}
	out := labelNameCounts{Names: len(values), Cardinality: make([]labelNameCount, 0, len(values))}
	for name, values := range values {
		out.Total += len(values)
		out.Cardinality = append(out.Cardinality, labelNameCount{Name: name, Count: len(values)})
	}
	slices.SortFunc(out.Cardinality, func(x, y labelNameCount) int {
		return cmp.Or(cmp.Compare(y.Count, x.Count), strings.Compare(x.Name, y.Name))
	})
	out.Cardinality = out.Cardinality[:min(req.limit, len(out.Cardinality))]
	return out, nil
}

type labelValueCount struct {
	Value string `json:"label_value"`
	Count int    `json:"series_count"`
}

type labelValueGroup struct {
	Name        string            `json:"label_name"`
	Values      int               `json:"label_values_count"`
	Count       int               `json:"series_count"`
	Cardinality []labelValueCount `json:"cardinality"`
}

type labelValueCounts struct {
	Total  int               `json:"series_count_total"`
	Labels []labelValueGroup `json:"labels"`
}

func (a *API) labelValueCounts(ctx context.Context, tenant string, req cardinalityRequest) (labelValueCounts, error) {
	values := make(map[string]map[string]int, len(req.names))
	seen := a.cardinalityDedup()
	total := 0
	var identity []byte
	err := a.eachCardinalityBackend(func(b backend) error {
		return b.cardinalityRows(ctx, tenant, cardinalityModeFor(req.active), func(row cardinalityRow) error {
			if seen != nil {
				identity = row.Labels.Bytes(identity)
				if _, ok := seen[string(identity)]; ok {
					return nil
				}
				seen[string(identity)] = struct{}{}
			}
			total++
			if !row.Compacted && matchesCardinality(row.Labels, req.matchers) {
				for name, count := range req.names {
					if value := row.Labels.Get(name); value != "" {
						if values[name] == nil {
							values[name] = make(map[string]int)
						}
						values[name][value] += count
					}
				}
			}
			return nil
		})
	})
	if err != nil {
		return labelValueCounts{}, err
	}
	out := labelValueCounts{Total: total, Labels: make([]labelValueGroup, 0, len(values))}
	for name, values := range values {
		group := labelValueGroup{Name: name, Values: len(values), Cardinality: make([]labelValueCount, 0, len(values))}
		for value, count := range values {
			group.Count += count
			group.Cardinality = append(group.Cardinality, labelValueCount{Value: value, Count: count})
		}
		slices.SortFunc(group.Cardinality, func(x, y labelValueCount) int {
			return cmp.Or(cmp.Compare(y.Count, x.Count), strings.Compare(x.Value, y.Value))
		})
		group.Cardinality = group.Cardinality[:min(req.limit, len(group.Cardinality))]
		out.Labels = append(out.Labels, group)
	}
	slices.SortFunc(out.Labels, func(x, y labelValueGroup) int {
		return cmp.Or(cmp.Compare(y.Count, x.Count), strings.Compare(x.Name, y.Name))
	})
	return out, nil
}

var errCardinalityTooLarge = errors.New("response too large: try increasing the requested shard count")

type histogramCardinality struct {
	Metric string  `json:"metric"`
	Series int     `json:"series_count"`
	Total  int     `json:"bucket_count"`
	Avg    float64 `json:"avg_bucket_count"`
	Min    int     `json:"min_bucket_count"`
	Max    int     `json:"max_bucket_count"`
}

type cardinalityData[T any] struct {
	Data []T `json:"data"`
}

func (a *API) activeCounts(ctx context.Context, tenant string, req cardinalityRequest, histogram bool, maxBytes int) (any, error) {
	ms, shardIndex, shardCount, shardErr := cardinalityShard(req.matchers)
	// The ingester's active-series postings lookup yields no rows when the
	// selector has no matchers, including after removing a shard matcher.
	if len(ms) == 0 {
		if histogram {
			return cardinalityData[histogramCardinality]{Data: []histogramCardinality{}}, nil
		}
		return cardinalityData[labels.Labels]{Data: []labels.Labels{}}, nil
	}
	seen := a.cardinalityDedup()
	var size int
	var identity []byte
	series := make([]labels.Labels, 0)
	metrics := make(map[string]histogramCardinality)
	// Use a head read for an invalid shard, because Mimir only rejects it
	// after finding a TSDB for the tenant, even when all its series are idle.
	err := a.eachCardinalityBackend(func(b backend) error {
		return b.cardinalityRows(ctx, tenant, cardinalityModeFor(shardErr == nil), func(row cardinalityRow) error {
			if shardErr != nil {
				return shardErr
			}
			if row.Compacted || (histogram && row.HistogramBuckets == nil) || !matchesCardinality(row.Labels, ms) || shardCount != 0 && labels.StableHash(row.Labels)%shardCount != shardIndex {
				return nil
			}
			identity = row.Labels.Bytes(identity)
			if seen != nil {
				if _, ok := seen[string(identity)]; ok {
					return nil
				}
				seen[string(identity)] = struct{}{}
			}
			size += len(identity)
			if size > maxBytes {
				return errCardinalityTooLarge
			}
			if !histogram {
				series = append(series, row.Labels)
				return nil
			}
			name := row.Labels.Get(labels.MetricName)
			n := *row.HistogramBuckets
			metric := metrics[name]
			if metric.Series == 0 {
				metric.Metric, metric.Min = name, n
			}
			metric.Series++
			metric.Total += n
			metric.Min, metric.Max = min(metric.Min, n), max(metric.Max, n)
			metrics[name] = metric
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	if !histogram {
		slices.SortFunc(series, labels.Compare)
		return cardinalityData[labels.Labels]{Data: series}, nil
	}
	out := make([]histogramCardinality, 0, len(metrics))
	for _, metric := range metrics {
		metric.Avg = float64(metric.Total) / float64(metric.Series)
		out = append(out, metric)
	}
	slices.SortFunc(out, func(x, y histogramCardinality) int { return strings.Compare(x.Metric, y.Metric) })
	return cardinalityData[histogramCardinality]{Data: out}, nil
}

func cardinalityShard(ms []*labels.Matcher) ([]*labels.Matcher, uint64, uint64, error) {
	for i, m := range ms {
		if m.Name != "__query_shard__" || m.Type != labels.MatchEqual {
			continue
		}
		left, right, found := strings.Cut(m.Value, "_of_")
		index, indexErr := strconv.ParseUint(left, 10, 64)
		count, countErr := strconv.ParseUint(right, 10, 64)
		if !found || strings.Contains(left, "_") || strings.Contains(right, "_") || indexErr != nil || countErr != nil || index == 0 || count == 0 || index > count {
			detail := fmt.Sprintf("invalid shard ID: %q", m.Value)
			if found && !strings.Contains(left, "_") && !strings.Contains(right, "_") {
				if err := cmp.Or(indexErr, countErr); err != nil {
					detail += ": " + err.Error()
				}
			}
			return ms, 0, 0, errors.New("rpc error: code = Internal desc = error listing active series: error removing shard matcher: " + detail)
		}
		return slices.Delete(ms, i, i+1), index - 1, count, nil
	}
	return ms, 0, 0, nil
}

func (a *API) eachCardinalityBackend(visit func(backend) error) error {
	if len(a.backends) == 0 {
		return errors.New("Prometheus cardinality backend unavailable")
	}
	for _, b := range a.backends {
		if err := visit(b); err != nil {
			return err
		}
	}
	return nil
}

func (a *API) cardinalityDedup() map[string]struct{} {
	if len(a.backends) <= 1 {
		return nil
	}
	return make(map[string]struct{})
}

// The auxiliary protocol transports ingester-head rows as a JSON array.
func (b backend) cardinalityRows(ctx context.Context, tenant string, mode cardinalityMode, visit func(cardinalityRow) error) error {
	path := b.url + "/prom/v1/cardinality?mode=" + string(mode)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	req.Header.Set(TenantHeader, tenant)
	resp, err := b.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("cardinality backend request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("cardinality backend returned HTTP %d", resp.StatusCode)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return errors.New("unexpected cardinality backend response content type")
	}
	reader := &io.LimitedReader{R: resp.Body, N: cardinalitySizeDefault + 1}
	decoder := json.NewDecoder(reader)
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return errors.New("invalid cardinality backend response")
	}
	for decoder.More() {
		var row cardinalityRow
		if err := decoder.Decode(&row); err != nil {
			return fmt.Errorf("invalid cardinality backend row: %w", err)
		}
		if err := visit(row); err != nil {
			return err
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
		return errors.New("incomplete or oversized cardinality backend response")
	}
	if _, err := decoder.Token(); err != io.EOF || reader.N == 0 {
		return errors.New("invalid or oversized cardinality backend response")
	}
	return nil
}
