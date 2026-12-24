package speedtester

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metacubex/mihomo/adapter/outbound"
	"github.com/metacubex/mihomo/constant"
)

func TestTransferSummaryAdd(t *testing.T) {
	summary := newTransferSummary()
	summary.add(nil)

	errorMessage := "download request to https://example.com/__down?bytes=1 failed: boom"
	summary.add(&downloadResult{error: errorMessage})
	if summary.successCount != 0 {
		t.Fatalf("expected successCount to remain 0, got %d", summary.successCount)
	}
	if len(summary.errors) != 1 {
		t.Fatalf("expected 1 error message, got %d", len(summary.errors))
	}
	if summary.errors[0] != errorMessage {
		t.Fatalf("expected error message %q, got %q", errorMessage, summary.errors[0])
	}

	summary.add(&downloadResult{error: errorMessage})
	if len(summary.errors) != 1 {
		t.Fatalf("expected duplicate errors to be deduplicated, got %d", len(summary.errors))
	}
	summary.add(&downloadResult{error: errorMessage + ", spent 100ms"})
	summary.add(&downloadResult{error: errorMessage + ", spent 250ms"})
	if len(summary.errors) != 1 {
		t.Fatalf("expected errors differing only by spent duration to deduplicate, got %d: %q", len(summary.errors), summary.errors)
	}

	summary.add(&downloadResult{bytes: 100, duration: time.Second})
	summary.add(&downloadResult{bytes: 50, duration: 2 * time.Second})

	if summary.successCount != 2 {
		t.Fatalf("expected successCount to be 2, got %d", summary.successCount)
	}
	if summary.totalBytes != 150 {
		t.Fatalf("expected totalBytes to be 150, got %d", summary.totalBytes)
	}
	if summary.totalDuration != 3*time.Second {
		t.Fatalf("expected totalDuration to be 3s, got %v", summary.totalDuration)
	}
	if summary.averageDuration() != 1500*time.Millisecond {
		t.Fatalf("expected averageDuration to be 1.5s, got %v", summary.averageDuration())
	}
}

func TestResultFormatErrors(t *testing.T) {
	result := &Result{}
	if result.FormatDownloadError() != "N/A" {
		t.Fatalf("expected empty download error to format as N/A, got %q", result.FormatDownloadError())
	}
	if result.FormatUploadError() != "N/A" {
		t.Fatalf("expected empty upload error to format as N/A, got %q", result.FormatUploadError())
	}

	result.DownloadError = "download failed: timeout"
	result.UploadError = "upload failed: status 500"
	if result.FormatDownloadError() != result.DownloadError {
		t.Fatalf("expected download error to pass through, got %q", result.FormatDownloadError())
	}
	if result.FormatUploadError() != result.UploadError {
		t.Fatalf("expected upload error to pass through, got %q", result.FormatUploadError())
	}

	result.DownloadSpeed = 1024
	result.UploadSpeed = 2048
	if result.FormatDownloadSpeed() != result.DownloadError {
		t.Fatalf("expected download speed to prefer error string, got %q", result.FormatDownloadSpeed())
	}
	if result.FormatUploadSpeed() != result.UploadError {
		t.Fatalf("expected upload speed to prefer error string, got %q", result.FormatUploadSpeed())
	}
	if result.FormatDownloadSpeedValue() == result.DownloadError {
		t.Fatalf("expected download speed value to ignore error string")
	}
	if result.FormatUploadSpeedValue() == result.UploadError {
		t.Fatalf("expected upload speed value to ignore error string")
	}
}

func TestDeduplicateProxies(t *testing.T) {
	t.Run("deduplicate by server and port", func(t *testing.T) {
		proxies := map[string]*CProxy{
			"proxy-a": {Config: map[string]any{"server": "1.1.1.1", "port": 443}},
			"proxy-b": {Config: map[string]any{"server": "1.1.1.1", "port": "443"}},
			"proxy-c": {Config: map[string]any{"server": "2.2.2.2", "port": float64(443)}},
		}

		results := deduplicateProxies(proxies)
		if len(results) != 2 {
			t.Fatalf("expected 2 proxies after deduplication, got %d", len(results))
		}
		if _, ok := results["proxy-c"]; !ok {
			t.Fatalf("expected proxy-c to remain")
		}
		duplicateCount := 0
		if _, ok := results["proxy-a"]; ok {
			duplicateCount++
		}
		if _, ok := results["proxy-b"]; ok {
			duplicateCount++
		}
		if duplicateCount != 1 {
			t.Fatalf("expected exactly one duplicate proxy to remain, got %d", duplicateCount)
		}
	})

	t.Run("SOCKS5 usernames distinguish nodes sharing an endpoint", func(t *testing.T) {
		socksProxy := func(username any) *CProxy {
			return &CProxy{Config: map[string]any{
				"type": "socks5", "server": "127.0.0.1", "port": 11080, "username": username,
			}}
		}
		proxies := map[string]*CProxy{
			"node-a":           socksProxy("node_a"),
			"node-a-duplicate": socksProxy("node_a"),
			"node-b":           socksProxy("node_b"),
			"node-c-upper":     {Config: map[string]any{"type": "SOCKS5", "server": "127.0.0.1", "port": 11080, "username": "node_c"}},
			"numeric-user":     socksProxy(123),
			"quoted-user":      socksProxy("123"),
		}

		results := deduplicateProxies(proxies)
		if len(results) != 4 {
			t.Fatalf("expected 4 distinct SOCKS5 users, got %d", len(results))
		}
		if _, ok := results["node-b"]; !ok {
			t.Fatal("expected the node with a different username to remain")
		}
		if _, ok := results["node-c-upper"]; !ok {
			t.Fatal("expected uppercase SOCKS5 type with a different username to remain")
		}
		_, numericUser := results["numeric-user"]
		_, quotedUser := results["quoted-user"]
		if numericUser == quotedUser {
			t.Fatal("expected the numeric username and its quoted form to deduplicate")
		}
	})

	t.Run("mapped ipv6 and ipv4 are deduplicated after normalization", func(t *testing.T) {
		proxies := map[string]*CProxy{
			"proxy-a": {Config: map[string]any{"server": convertMappedIPv6ToIPv4("::ffff:1.1.1.1"), "port": 443}},
			"proxy-b": {Config: map[string]any{"server": "1.1.1.1", "port": 443}},
		}

		results := deduplicateProxies(proxies)
		if len(results) != 1 {
			t.Fatalf("expected 1 proxy after deduplication, got %d", len(results))
		}
	})

	t.Run("missing server or port is not deduplicated", func(t *testing.T) {
		proxies := map[string]*CProxy{
			"proxy-a": {Config: map[string]any{"server": "1.1.1.1"}},
			"proxy-b": {Config: map[string]any{"server": "1.1.1.1", "port": 80}},
			"proxy-c": {Config: map[string]any{"port": 80}},
		}

		results := deduplicateProxies(proxies)
		if len(results) != 3 {
			t.Fatalf("expected proxies to remain when server or port missing, got %d", len(results))
		}
	})
}

type stubProxy struct {
	constant.Proxy
	name string
	dial func(ctx context.Context, metadata *constant.Metadata) (net.Conn, error)
}

func (p *stubProxy) Name() string                  { return p.name }
func (p *stubProxy) Type() constant.AdapterType    { return constant.Shadowsocks }
func (p *stubProxy) Addr() string                  { return "" }
func (p *stubProxy) ProxyInfo() constant.ProxyInfo { return constant.ProxyInfo{} }
func (p *stubProxy) DialContext(ctx context.Context, metadata *constant.Metadata) (constant.Conn, error) {
	conn, err := p.dial(ctx, metadata)
	if err != nil {
		return nil, err
	}
	return outbound.NewConn(conn, p), nil
}

func TestLatencyProbeEarlyStopAndTimeoutCap(t *testing.T) {
	if got := resolveLatencyProbeTimeout(10 * time.Second); got != latencyProbeMaxTimeout {
		t.Fatalf("expected probe timeout capped at %v, got %v", latencyProbeMaxTimeout, got)
	}
	if got := resolveLatencyProbeTimeout(0); got != latencyProbeMaxTimeout {
		t.Fatalf("expected zero max-latency to use %v, got %v", latencyProbeMaxTimeout, got)
	}
	if got := resolveLatencyProbeTimeout(800 * time.Millisecond); got != 800*time.Millisecond {
		t.Fatalf("expected 800ms probe timeout, got %v", got)
	}

	var calls atomic.Int32
	proxy := &stubProxy{
		name: "dead",
		dial: func(context.Context, *constant.Metadata) (net.Conn, error) {
			calls.Add(1)
			return nil, errors.New("connection refused")
		},
	}
	st := &SpeedTester{
		config:      &Config{MaxLatency: 5 * time.Second, Parallel: 1},
		downloadURL: "http://127.0.0.1:1/test",
		mode:        SpeedModeFast,
	}
	res := st.testLatency(context.Background(), proxy, st.config.MaxLatency, nil)
	if calls.Load() != latencyEarlyStopFailures {
		t.Fatalf("expected dead node probe to stop after %d failures, got %d", latencyEarlyStopFailures, calls.Load())
	}
	if res.packetLoss != 100 {
		t.Fatalf("expected 100%% packet loss, got %v", res.packetLoss)
	}
	if res.lastError == "" {
		t.Fatal("expected lastError to be populated when all probes fail")
	}
}

func TestTestProxiesUntilParallelOrderingAndEarlyStop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	var inFlight, maxInFlight atomic.Int32
	dialer := &net.Dialer{}
	addr := srv.Listener.Addr().String()
	makeLocalProxy := func(name string, delay time.Duration) *CProxy {
		return &CProxy{
			Proxy: &stubProxy{
				name: name,
				dial: func(ctx context.Context, _ *constant.Metadata) (net.Conn, error) {
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					defer inFlight.Add(-1)
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(delay):
					}
					return dialer.DialContext(ctx, "tcp", addr)
				},
			},
			Config: map[string]any{"name": name},
		}
	}

	proxies := map[string]*CProxy{
		"a": makeLocalProxy("a", 25*time.Millisecond),
		"b": makeLocalProxy("b", 10*time.Millisecond),
		"c": makeLocalProxy("c", 5*time.Millisecond),
	}
	st := &SpeedTester{
		config:      &Config{MaxLatency: time.Second, Parallel: 3},
		downloadURL: srv.URL,
		mode:        SpeedModeFast,
	}

	var order []string
	st.TestProxiesUntil(proxies, func(res *Result) bool {
		order = append(order, res.ProxyName)
		return true
	})
	want := []string{"a", "b", "c"}
	if !slices.Equal(order, want) {
		t.Fatalf("expected deterministic order %v, got %v", want, order)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected parallel execution with maxInFlight >= 2, got %d", maxInFlight.Load())
	}

	order = nil
	st.TestProxiesUntil(proxies, func(res *Result) bool {
		order = append(order, res.ProxyName)
		return false
	})
	if !slices.Equal(order, []string{"a"}) {
		t.Fatalf("expected early stop after first emitted item, got %v", order)
	}
}

func TestGroupProxiesByDNSContiguousOrder(t *testing.T) {
	dns1, dns2 := &proxyDNS{}, &proxyDNS{}
	batches := groupProxiesByDNS(map[string]*CProxy{
		"a": {dns: dns1},
		"b": {dns: dns2},
		"c": {dns: dns1},
	})
	if len(batches) != 3 {
		t.Fatalf("expected 3 contiguous DNS batches, got %d", len(batches))
	}
	if batches[0].items[0].name != "a" || batches[1].items[0].name != "b" || batches[2].items[0].name != "c" {
		t.Fatalf("expected global order a, b, c, got %+v", batches)
	}
}
