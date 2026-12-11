package promapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
)

type userStats struct {
	IngestionRate     float64 `json:"ingestionRate"`
	NumSeries         uint64  `json:"numSeries"`
	APIIngestionRate  float64 `json:"APIIngestionRate"`
	RuleIngestionRate float64 `json:"RuleIngestionRate"`
}

func (a *API) userStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	tenant, ok := a.authorizedTenant(r)
	if !ok {
		writeUnauthorized(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), maxQueryTime)
	defer cancel()

	// Each backend reports its local intake head. Counts and rates are
	// additive across disjoint intake shards.
	var total userStats
	for _, b := range a.backends {
		stats, err := b.userStats(ctx, tenant)
		if err != nil {
			writeDiscoveryError(w, err)
			return
		}
		if stats.NumSeries > math.MaxUint64-total.NumSeries {
			writeDiscoveryError(w, errors.New("tenant series count overflow"))
			return
		}
		total.IngestionRate += stats.IngestionRate
		total.NumSeries += stats.NumSeries
		total.APIIngestionRate += stats.APIIngestionRate
		total.RuleIngestionRate += stats.RuleIngestionRate
	}
	body, err := json.Marshal(total)
	if err != nil {
		writeDiscoveryError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (b backend) userStats(ctx context.Context, tenant string) (userStats, error) {
	var stats userStats
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.url+"/prom/v1/user_stats", nil)
	if err != nil {
		return stats, err
	}
	req.Header.Set(TenantHeader, tenant)
	resp, err := b.client.Do(req)
	if err != nil {
		return stats, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return stats, fmt.Errorf("stats backend returned HTTP %d", resp.StatusCode)
	}
	const maxStatsBody = 4096
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStatsBody+1))
	if err != nil {
		return stats, err
	}
	if len(body) > maxStatsBody {
		return stats, errors.New("stats backend response too large")
	}
	var decoded *userStats
	if err := json.Unmarshal(body, &decoded); err != nil || decoded == nil {
		return stats, errors.New("invalid stats backend response")
	}
	return *decoded, nil
}
