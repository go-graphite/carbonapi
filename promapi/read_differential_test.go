package promapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/prometheus/prometheus/prompb"
)

// PROMETHEUS_REMOTE_READ_ORACLE may point to a stock Prometheus binary. The same
// deterministic write batch seeds its private TSDB and the routed backend fixture.
func TestRemoteReadPrometheusTSDB(t *testing.T) {
	prometheus := os.Getenv("PROMETHEUS_REMOTE_READ_ORACLE")
	if prometheus == "" {
		t.Skip("set PROMETHEUS_REMOTE_READ_ORACLE to run the stock Prometheus differential")
	}
	// testing cancels t.Context before running cleanup, so keep the oracle
	// alive until its cleanup can send an interrupt and wait.
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	t.Cleanup(cancel)
	client := &http.Client{Timeout: time.Second}
	oracle := startReadOracle(t, ctx, client, prometheus)
	fixture := readFixture(false)
	write := prompb.WriteRequest{Timeseries: fixture}
	data, err := write.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	status, _, body := oracleReadRequest(t, ctx, client, oracle+"/api/v1/write", snappy.Encode(nil, data))
	if status != http.StatusNoContent {
		t.Fatalf("seed stock TSDB: HTTP %d: %s", status, body)
	}

	all := fixtureQuery(1000, 4000, "demo_.*")
	absent := fixtureQuery(1000, 4000, "absent")
	partial := fixtureQuery(2000, 3000, "demo_.*")
	mux := fixtureReadAPI(t, fixture, QueryLimits{}, all, absent, partial)
	for _, tc := range []struct {
		name    string
		format  prompb.ReadRequest_ResponseType
		queries []*prompb.Query
	}{
		{"sampled", prompb.ReadRequest_SAMPLES, []*prompb.Query{all, absent, partial}},
		{"streamed", prompb.ReadRequest_STREAMED_XOR_CHUNKS, []*prompb.Query{all, absent, partial}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := encodeReadFixture(t, &prompb.ReadRequest{Queries: tc.queries, AcceptedResponseTypes: []prompb.ReadRequest_ResponseType{tc.format}})
			code, header, want := oracleReadRequest(t, ctx, client, oracle+"/api/v1/read", req)
			got := invokeRead(mux, "/api/v1/read", req, "identity")
			if code != http.StatusOK || got.Code != code || got.Header().Get("Content-Type") != header.Get("Content-Type") ||
				got.Header().Get("Content-Encoding") != header.Get("Content-Encoding") {
				t.Fatalf("CarbonAPI %d %v, Prometheus %d %v (%s)", got.Code, got.Header(), code, header, want)
			}
			equalRemoteRead(t, decodeRemoteResponse(t, got.Header(), got.Body.Bytes(), len(tc.queries)),
				decodeRemoteResponse(t, header, want, len(tc.queries)))
			if !bytes.Equal(got.Body.Bytes(), want) {
				t.Fatalf("CarbonAPI wire %x, Prometheus %x", got.Body.Bytes(), want)
			}
			t.Logf("%d queries, exact HTTP %d, Content-Type, Content-Encoding and %d body bytes", len(tc.queries), code, len(want))
		})
	}
}

func oracleReadRequest(t *testing.T, ctx context.Context, client *http.Client, url string, data []byte) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "snappy")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("X-Prometheus-Remote-Read-Version", "0.1.0")
	req.Header.Set("X-Prometheus-Remote-Write-Version", "0.1.0")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, body
}

func startReadOracle(t *testing.T, ctx context.Context, client *http.Client, binary string) string {
	t.Helper()
	dir := t.TempDir()
	config := filepath.Join(dir, "prometheus.yml")
	if err := os.WriteFile(config, []byte("scrape_configs: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(dir, "prometheus.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.CommandContext(ctx, binary, "--config.file="+config, "--storage.tsdb.path="+filepath.Join(dir, "tsdb"),
		"--web.enable-remote-write-receiver", "--web.listen-address=127.0.0.1:0", "--log.format=json")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	t.Logf("stock Prometheus PID %d", cmd.Process.Pid)
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case err := <-finished:
			if err != nil {
				out, _ := os.ReadFile(log.Name())
				t.Errorf("stock Prometheus exit: %v\n%s", err, out)
			}
		case <-time.After(time.Second):
			_ = cmd.Process.Kill()
			<-finished
			t.Error("stock Prometheus did not stop after interrupt")
		}
	})
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var address string
	for {
		if address == "" {
			out, err := os.ReadFile(log.Name())
			if err != nil {
				t.Fatal(err)
			}
			for line := range bytes.SplitSeq(out, []byte{'\n'}) {
				var entry struct{ Msg, Address string }
				if json.Unmarshal(line, &entry) == nil && entry.Msg == "Listening on" && strings.HasPrefix(entry.Address, "127.0.0.1:") {
					address = "http://" + entry.Address
					break
				}
			}
		}
		if address != "" {
			r, _ := http.NewRequestWithContext(ctx, http.MethodGet, address+"/-/ready", nil)
			if response, err := client.Do(r); err == nil {
				response.Body.Close()
				if response.StatusCode == http.StatusOK {
					return address
				}
			}
		}
		select {
		case <-tick.C:
		case err := <-finished:
			finished <- err
			out, _ := os.ReadFile(log.Name())
			t.Fatalf("Prometheus exited before readiness: %v\n%s", err, out)
		case <-ctx.Done():
			out, _ := os.ReadFile(log.Name())
			t.Fatalf("Prometheus readiness: %v\n%s", ctx.Err(), out)
		}
	}
}
