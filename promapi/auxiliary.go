package promapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	jsoniter "github.com/json-iterator/go"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/promql/parser"
)

// Kept in step with go-carbon's independent auxiliary protocol. Sample select
// versions and sample encodings are deliberately not involved.
type auxiliaryRequest struct {
	Version               int    `json:"version"`
	Tenant                string `json:"tenant"`
	Start, End            int64
	Matchers              [][]promwire.Matcher
	Metric                string
	Limit, LimitPerMetric int32
}

func (a *API) auxiliary(ctx context.Context, path string, req auxiliaryRequest) (prompb.WriteRequest, error) {
	var out prompb.WriteRequest
	body, err := json.Marshal(req)
	if err != nil {
		return out, err
	}
	for _, b := range a.backends {
		result, err := b.readAuxiliary(ctx, path, req.Tenant, body)
		if err != nil {
			return out, err
		}
		out.Timeseries = append(out.Timeseries, result.Timeseries...)
		out.Metadata = append(out.Metadata, result.Metadata...)
	}
	return out, nil
}

func (b backend) readAuxiliary(ctx context.Context, path, tenant string, body []byte) (prompb.WriteRequest, error) {
	var out prompb.WriteRequest
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url+"/prom/v1/"+path, bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(TenantHeader, tenant)
	req.Header["Idempotency-Key"] = nil
	resp, err := b.client.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return out, fmt.Errorf("%s backend returned HTTP %d", path, resp.StatusCode)
	}
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || contentType != "application/x-protobuf" {
		return out, errors.New("unexpected auxiliary response content type")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return out, err
	}
	if len(data) > maxResponseSize {
		return out, errors.New("auxiliary backend response too large")
	}
	err = out.Unmarshal(data)
	return out, err
}

type apiExemplar struct {
	Labels    exemplarLabels `json:"labels"`
	Value     exemplarValue  `json:"value"`
	Timestamp exemplarTime   `json:"timestamp"`
}

type exemplarLabels labels.Labels

func (ls exemplarLabels) MarshalJSON() ([]byte, error) {
	stream := jsoniter.NewStream(jsoniter.ConfigCompatibleWithStandardLibrary, nil, 128)
	writeLabelSet(stream, labels.Labels(ls))
	return stream.Buffer(), stream.Error
}

type exemplarValue float64

func (v exemplarValue) MarshalJSON() ([]byte, error) {
	return appendQuotedFloat(nil, float64(v), false), nil
}

type exemplarTime int64

func (t exemplarTime) MarshalJSON() ([]byte, error) {
	return appendMillis(nil, int64(t)), nil
}

type apiExemplarSeries struct {
	SeriesLabels exemplarLabels `json:"seriesLabels"`
	Exemplars    []apiExemplar  `json:"exemplars"`
	key          string
}

func (a *API) queryExemplars(w http.ResponseWriter, r *http.Request) {
	tenant, ok := a.parseQueryForm(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), a.limits.defaults().Timeout)
	defer cancel()
	start, err := parseExemplarTime(r.FormValue("start"), time.Unix(math.MinInt64/1000+62135596801, 0).UTC())
	if err != nil {
		writeError(w, 400, "bad_data", fmt.Errorf("invalid parameter %q: invalid time value for '%s': %w", "start", "start", err))
		return
	}
	end, err := parseExemplarTime(r.FormValue("end"), time.Unix(math.MaxInt64/1000-62135596801, 999999999).UTC())
	if err != nil {
		writeError(w, 400, "bad_data", fmt.Errorf("invalid parameter %q: invalid time value for '%s': %w", "end", "end", err))
		return
	}
	if end.Before(start) {
		writeError(w, 400, "bad_data", errors.New("end timestamp must not be before start timestamp"))
		return
	}
	expression := r.FormValue("query")
	if err := a.limits.validateExpressionSize(expression); err != nil {
		writeError(w, http.StatusBadRequest, "bad_data", err)
		return
	}
	expr, err := a.parser.ParseExpr(expression)
	if err != nil {
		writeError(w, 400, "bad_data", err)
		return
	}
	selectors := parser.ExtractSelectors(expr)
	if len(selectors) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	req := auxiliaryRequest{Version: 1, Tenant: tenant, Start: start.UnixMilli(), End: end.UnixMilli()}
	for _, selector := range selectors {
		req.Matchers = append(req.Matchers, wireMatchers(selector))
	}
	release, ok := a.admit(w, ctx, tenant, false)
	if !ok {
		return
	}
	defer release()
	result, err := a.auxiliary(ctx, "exemplars", req)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "execution", err)
		return
	}
	out := make([]apiExemplarSeries, 0)
	bySeries := make(map[string]int)
	for _, ts := range result.Timeseries {
		ls := protoLabels(ts.Labels)
		key := mimirExemplarKey(ls)
		i, ok := bySeries[key]
		if !ok {
			i = len(out)
			bySeries[key] = i
			out = append(out, apiExemplarSeries{SeriesLabels: exemplarLabels(ls), key: key, Exemplars: make([]apiExemplar, 0, len(ts.Exemplars))})
		}
		es := make([]apiExemplar, 0, len(ts.Exemplars))
		for _, e := range ts.Exemplars {
			es = append(es, apiExemplar{Labels: exemplarLabels(protoLabels(e.Labels)), Value: exemplarValue(e.Value), Timestamp: exemplarTime(e.Timestamp)})
		}
		if ok {
			out[i].Exemplars = mergeAPIExemplars(out[i].Exemplars, es)
		} else {
			out[i].Exemplars = es
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].key < out[j].key
	})
	writeJSON(w, response{Status: "success", Data: out}, false)
}

// Mimir's distributor merges replicas by timestamp, preserving the first
// backend on ties (including when native histogram exemplars share a timestamp).
func mergeAPIExemplars(a, b []apiExemplar) []apiExemplar {
	out := make([]apiExemplar, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i].Timestamp < b[j].Timestamp {
			out = append(out, a[i])
			i++
		} else if a[i].Timestamp > b[j].Timestamp {
			out = append(out, b[j])
			j++
		} else {
			out = append(out, a[i])
			i++
			j++
		}
	}
	out = append(out, a[i:]...)
	return append(out, b[j:]...)
}
func protoLabels(ls []prompb.Label) labels.Labels {
	b := labels.NewScratchBuilder(len(ls))
	for _, l := range ls {
		if l.Value != "" {
			b.Add(l.Name, l.Value)
		}
	}
	b.Sort()
	return b.Labels()
}

type apiMetadata struct {
	Type string `json:"type"`
	Help string `json:"help"`
	Unit string `json:"unit"`
}

func metricMetadata(m prompb.MetricMetadata) apiMetadata {
	types := [...]string{"unknown", "counter", "gauge", "histogram", "gaugehistogram", "summary", "info", "stateset"}
	typ := "unknown"
	if m.Type >= 0 && int(m.Type) < len(types) {
		typ = types[m.Type]
	}
	return apiMetadata{Type: typ, Help: m.Help, Unit: m.Unit}
}

func (a *API) metadata(w http.ResponseWriter, r *http.Request, frontend bool) {
	tenant, ok := a.parseQueryForm(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), a.limits.defaults().Timeout)
	defer cancel()
	req := auxiliaryRequest{Version: 1, Tenant: tenant, Metric: r.FormValue("metric"), Limit: -1, LimitPerMetric: -1}
	for _, param := range []struct {
		name  string
		value *int32
	}{{"limit", &req.Limit}, {"limit_per_metric", &req.LimitPerMetric}} {
		if s := r.FormValue(param.name); s != "" {
			n, err := strconv.ParseInt(s, 10, 32)
			if err != nil {
				contentType := "application/json"
				// With identity encoding the direct querier commits the
				// error status before setting the JSON content type.
				if !frontend && gzipMinimum(strings.Join(r.Header.Values("Accept-Encoding"), ",")) == 0 {
					contentType = "text/plain; charset=utf-8"
				}
				writeErrorWithContentType(w, http.StatusBadRequest, "", errors.New(param.name+" must be a number"), contentType)
				return
			}
			*param.value = int32(n)
		}
	}
	release, ok := a.admit(w, ctx, tenant, false)
	if !ok {
		return
	}
	defer release()
	result, err := a.auxiliary(ctx, "metadata", req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "", err)
		return
	}
	sets := make(map[string]map[apiMetadata]bool)
	for _, m := range result.Metadata {
		if req.Metric != "" && m.MetricFamilyName != req.Metric {
			continue
		}
		if sets[m.MetricFamilyName] == nil {
			sets[m.MetricFamilyName] = make(map[apiMetadata]bool)
		}
		sets[m.MetricFamilyName][metricMetadata(m)] = true
	}
	out := make(map[string][]apiMetadata)
	names := make([]string, 0, len(sets))
	for name := range sets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if req.Limit >= 0 && len(out) >= int(req.Limit) {
			break
		}
		values := make([]apiMetadata, 0, len(sets[name]))
		for m := range sets[name] {
			values = append(values, m)
		}
		sort.Slice(values, func(i, j int) bool {
			a, b := values[i], values[j]
			if a.Type != b.Type {
				return a.Type < b.Type
			}
			if a.Help != b.Help {
				return a.Help < b.Help
			}
			return a.Unit < b.Unit
		})
		if req.LimitPerMetric > 0 && len(values) > int(req.LimitPerMetric) {
			values = values[:req.LimitPerMetric]
		}
		out[name] = values
	}
	writeJSON(w, response{Status: "success", Data: out}, false)
}

func parseExemplarTime(s string, def time.Time) (time.Time, error) {
	if s == "" || s == def.Format(time.RFC3339Nano) {
		return def, nil
	}
	if t, err := parseTime(s, def); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cannot parse %q to a valid timestamp", s)
}

// Mimir's distributor orders serialized label keys, which can differ from
// labels.Compare when one label value prefixes another and more labels follow.
func mimirExemplarKey(ls labels.Labels) string {
	var b []byte
	ls.Range(func(l labels.Label) {
		b = append(b, 0xff)
		b = append(b, l.Name...)
		b = append(b, 0xff)
		b = append(b, l.Value...)
	})
	return string(b)
}
