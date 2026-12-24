package speedtester

import (
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/metacubex/mihomo/constant"
)

const clashConfig = `proxies:
  - {name: "ss", type: ss, server: 1.2.3.4, port: 8388, cipher: aes-128-gcm, password: pass}
  - {name: "trojan", type: trojan, server: 1.2.3.5, port: 443, password: pass}
  - {name: "trusttunnel", type: trusttunnel, server: 1.2.3.6, port: 443, username: user, password: pass}
  - {name: "direct", type: direct}
  - {name: "broken", type: no-such-type, server: 1.2.3.7, port: 443}
  - {name: "ss", type: ss, server: 1.2.3.8, port: 8388, cipher: aes-128-gcm, password: pass}
`

func newLoadTester(t *testing.T, configPaths, filterRegex string) *SpeedTester {
	t.Helper()
	st, err := New(&Config{
		ConfigPaths: configPaths,
		FilterRegex: filterRegex,
		ServerURL:   "https://example.com",
		Mode:        SpeedModeFast,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	return st
}

func serveConfig(t *testing.T, status int, contentType, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func proxyNames(proxies map[string]*CProxy) []string {
	names := make([]string, 0, len(proxies))
	for name := range proxies {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func assertWarnings(t *testing.T, warnings []string, want []string) {
	t.Helper()
	if !slices.Equal(warnings, want) {
		t.Fatalf("expected warnings %q, got %q", want, warnings)
	}
}

func TestLoadProxiesFromClashYAML(t *testing.T) {
	server := serveConfig(t, http.StatusOK, "text/yaml", clashConfig)
	st := newLoadTester(t, server.URL, ".+")

	proxies, warnings, err := st.LoadProxies()
	if err != nil {
		t.Fatalf("LoadProxies failed: %v", err)
	}
	// A node the kernel cannot parse and a duplicate name are skipped with a
	// warning, a built-in adapter is dropped silently, and an outbound type the
	// old allow list did not know is kept.
	if got := proxyNames(proxies); !slices.Equal(got, []string{"ss", "trojan", "trusttunnel"}) {
		t.Fatalf("expected the usable proxies to be loaded, got %q", got)
	}
	assertWarnings(t, warnings, []string{
		"skip proxy broken: unsupport proxy type: no-such-type",
		"skip proxy ss: duplicate name",
	})
	if proxyType := proxies["trusttunnel"].Type(); proxyType != constant.TrustTunnel {
		t.Fatalf("expected trusttunnel to keep its type, got %s", proxyType)
	}
}

func TestLoadProxiesFromShareLinks(t *testing.T) {
	links := "trojan://pass@1.2.3.4:443#node%201\n" +
		"ss://" + base64.RawURLEncoding.EncodeToString([]byte("aes-128-gcm:pass")) + "@1.2.3.5:8388#node%202\n"
	server := serveConfig(t, http.StatusOK, "text/plain", base64.StdEncoding.EncodeToString([]byte(links)))
	st := newLoadTester(t, server.URL, ".+")

	proxies, warnings, err := st.LoadProxies()
	if err != nil {
		t.Fatalf("LoadProxies failed: %v", err)
	}
	if got := proxyNames(proxies); !slices.Equal(got, []string{"node 1", "node 2"}) {
		t.Fatalf("expected the share links to be converted, got %q", got)
	}
	assertWarnings(t, warnings, []string{
		fmt.Sprintf("config %s is not clash yaml, its share links were parsed instead", server.URL),
	})
}

func TestLoadProxiesHintsAtUserAgentOnRejection(t *testing.T) {
	// A rejection that depends on the client comes with a hint naming -ua, a
	// plain wrong url does not.
	tests := []struct {
		name   string
		status int
		body   string
		wantUA bool
	}{
		{name: "rejected client", status: http.StatusUnprocessableEntity, body: `{"message":"unknown client"}`, wantUA: true},
		{name: "forbidden", status: http.StatusForbidden, body: "forbidden", wantUA: true},
		{name: "not found", status: http.StatusNotFound, body: "not found", wantUA: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := serveConfig(t, tt.status, "text/plain", tt.body)
			st := newLoadTester(t, server.URL, ".+")

			_, warnings, err := st.LoadProxies()
			if err != nil {
				t.Fatalf("LoadProxies failed: %v", err)
			}
			if len(warnings) != 1 {
				t.Fatalf("expected exactly 1 warning, got %q", warnings)
			}
			hint := " (the server picks the format and the nodes from the User-Agent, pass a current client one with -ua, e.g. mihomo/" + MihomoVersion() + ")"
			if got := strings.HasSuffix(warnings[0], hint); got != tt.wantUA {
				t.Fatalf("expected hint %v, got %q", tt.wantUA, warnings[0])
			}
		})
	}
}

func TestDefaultFetchConfigUA(t *testing.T) {
	version := MihomoVersion()
	if info, ok := debug.ReadBuildInfo(); ok && len(info.Deps) > 0 {
		if version == "" || version == constant.Version {
			t.Fatalf("expected the real core version from the build info, got %q", version)
		}
	} else if version != constant.Version {
		t.Fatalf("expected fallback core version %q without build info deps, got %q", constant.Version, version)
	}
	if got := defaultFetchConfigUA(); got != "clash.meta/"+version {
		t.Fatalf("expected the mihomo kernel User-Agent, got %q", got)
	}
}

func TestFetchHTTPConfigSendsConfigUA(t *testing.T) {
	var mutex sync.Mutex
	var userAgents []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mutex.Lock()
		userAgents = append(userAgents, r.Header.Get("User-Agent"))
		mutex.Unlock()
		io.WriteString(w, clashConfig)
	}))
	t.Cleanup(server.Close)

	for _, custom := range []string{"", "clash-verge/v2.4.2"} {
		st := newLoadTester(t, server.URL, ".+")
		st.config.UserAgent = custom
		if _, _, err := st.LoadProxies(); err != nil {
			t.Fatalf("LoadProxies failed: %v", err)
		}
	}

	mutex.Lock()
	defer mutex.Unlock()
	want := []string{defaultFetchConfigUA(), "clash-verge/v2.4.2"}
	if !slices.Equal(userAgents, want) {
		t.Fatalf("expected the User-Agents %q, got %q", want, userAgents)
	}
}

func TestLoadProxiesFromLocalFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(clashConfig), 0o644); err != nil {
		t.Fatalf("write config failed: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	st := newLoadTester(t, path+","+missing, ".+")

	proxies, warnings, err := st.LoadProxies()
	if err != nil {
		t.Fatalf("LoadProxies failed: %v", err)
	}
	if len(proxies) != 3 {
		t.Fatalf("expected 3 proxies, got %d", len(proxies))
	}
	// The failing source is reported, the other one still contributes its nodes.
	if len(warnings) != 3 || !strings.HasPrefix(warnings[2], "failed to load config "+missing+":") {
		t.Fatalf("expected the missing file to be reported, got %q", warnings)
	}
}

// A source that answers something unusable must say what it got instead of
// quietly contributing zero nodes, which used to end in a TUI showing 0/0.
func TestLoadProxiesReportsUnusableConfig(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
		wantWarning string
	}{
		{
			name:        "empty body",
			status:      http.StatusOK,
			wantWarning: "no proxies found in config ",
		},
		{
			name:        "json body",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"message":"forbidden"}`,
			wantWarning: "no proxies found in config ",
		},
		{
			name:        "sing-box body",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"outbounds": [{"type": "direct", "tag": "direct"}]}`,
			wantWarning: "top-level keys: outbounds",
		},
		{
			name:        "yaml without proxies",
			status:      http.StatusOK,
			contentType: "text/yaml",
			body:        "proxy-groups:\n  - {name: auto, type: select, proxies: [DIRECT]}\n",
			wantWarning: "top-level keys: proxy-groups",
		},
		{
			name:        "http error status",
			status:      http.StatusForbidden,
			contentType: "text/html",
			body:        "<html>subscribe: invalid token</html>",
			wantWarning: "failed: unexpected http status 403 Forbidden, response: subscribe: invalid token",
		},
		{
			name:        "rejected client",
			status:      http.StatusUnprocessableEntity,
			contentType: "application/json",
			body:        `{"code":"NO_COMPATIBLE_NODES","message":"\u5f53\u524d\u5ba2\u6237\u7aef\u6ca1\u6709\u517c\u5bb9\u8282\u70b9"}`,
			wantWarning: `422 Unprocessable Entity, response: {"code":"NO_COMPATIBLE_NODES","message":"当前客户端没有兼容节点"}`,
		},
		{
			name:        "long error page",
			status:      http.StatusInternalServerError,
			contentType: "text/html",
			body:        "<html><body>" + strings.Repeat("x", maxErrorExcerptRunes*2) + "</body></html>",
			wantWarning: "500 Internal Server Error, response: " + strings.Repeat("x", maxErrorExcerptRunes) + "...",
		},
		{
			name:        "unparseable body",
			status:      http.StatusOK,
			contentType: "text/html",
			body:        "<!DOCTYPE html><html><body>please log in first</body></html>",
			wantWarning: "unable to parse config ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := serveConfig(t, tt.status, tt.contentType, tt.body)
			st := newLoadTester(t, server.URL, ".+")

			proxies, warnings, err := st.LoadProxies()
			if err != nil {
				t.Fatalf("LoadProxies failed: %v", err)
			}
			if len(proxies) != 0 {
				t.Fatalf("expected no proxies, got %q", proxyNames(proxies))
			}
			if len(warnings) != 1 {
				t.Fatalf("expected exactly 1 warning, got %q", warnings)
			}
			if !strings.Contains(warnings[0], tt.wantWarning) {
				t.Fatalf("expected warning to contain %q, got %q", tt.wantWarning, warnings[0])
			}
			if strings.Contains(warnings[0], "<html>") || strings.Contains(warnings[0], "please log in") {
				t.Fatalf("expected the response body to stay out of the warning, got %q", warnings[0])
			}
		})
	}

	t.Run("body details", func(t *testing.T) {
		server := serveConfig(t, http.StatusOK, "application/json", `{"message":"forbidden"}`)
		st := newLoadTester(t, server.URL, ".+")

		_, warnings, err := st.LoadProxies()
		if err != nil {
			t.Fatalf("LoadProxies failed: %v", err)
		}
		assertWarnings(t, warnings, []string{
			fmt.Sprintf("no proxies found in config %s (http 200 OK, 23 bytes, content-type application/json, top-level keys: message)", server.URL),
		})
	})

	t.Run("empty body details", func(t *testing.T) {
		server := serveConfig(t, http.StatusOK, "", "")
		st := newLoadTester(t, server.URL, ".+")

		_, warnings, err := st.LoadProxies()
		if err != nil {
			t.Fatalf("LoadProxies failed: %v", err)
		}
		assertWarnings(t, warnings, []string{
			fmt.Sprintf("no proxies found in config %s (http 200 OK, 0 bytes (empty), top-level keys: none)", server.URL),
		})
	})
}

func TestLoadProxiesReportsFilterMismatch(t *testing.T) {
	server := serveConfig(t, http.StatusOK, "text/yaml", clashConfig)
	st := newLoadTester(t, server.URL, "nothing-matches-this")

	proxies, warnings, err := st.LoadProxies()
	if err != nil {
		t.Fatalf("LoadProxies failed: %v", err)
	}
	if len(proxies) != 0 {
		t.Fatalf("expected the filter to drop every proxy, got %q", proxyNames(proxies))
	}
	if len(warnings) != 3 {
		t.Fatalf("expected the skip warnings and the filter warning, got %q", warnings)
	}
	want := `the filters -f "nothing-matches-this" and -b "" match none of the 3 loaded proxies`
	if warnings[2] != want {
		t.Fatalf("expected warning %q, got %q", want, warnings[2])
	}
}

func TestLoadProxiesRejectsInvalidFilterRegex(t *testing.T) {
	st := newLoadTester(t, "unused.yaml", "[")
	if _, _, err := st.LoadProxies(); err == nil {
		t.Fatal("expected an error for an invalid filter regex")
	}
}

func TestParseProxyServer(t *testing.T) {
	tests := []struct {
		server string
		scheme string
		want   string
	}{
		{server: "127.0.0.1:7890", scheme: "https", want: "http://127.0.0.1:7890"},
		{server: "127.0.0.1:7890", scheme: "http", want: "http://127.0.0.1:7890"},
		{server: "127.0.0.1", scheme: "https", want: "http://127.0.0.1:80"},
		{server: "http://127.0.0.1:7890", scheme: "https", want: "http://127.0.0.1:7890"},
		{server: "http=127.0.0.1:7890;https=127.0.0.1:7891;socks=127.0.0.1:7892", scheme: "https", want: "http://127.0.0.1:7891"},
		{server: "http=127.0.0.1:7890;https=127.0.0.1:7891;socks=127.0.0.1:7892", scheme: "http", want: "http://127.0.0.1:7890"},
		{server: "http=127.0.0.1:7890; socks=127.0.0.1:7892", scheme: "https", want: "http://127.0.0.1:7890"},
		{server: "https=127.0.0.1:7893", scheme: "https", want: "http://127.0.0.1:7893"},
		{server: "https=https://127.0.0.1:7893", scheme: "https", want: "https://127.0.0.1:7893"},
		{server: "socks=127.0.0.1:7890", scheme: "https", want: "socks5://127.0.0.1:7890"},
		{server: "socks=127.0.0.1:7890", scheme: "http", want: "socks5://127.0.0.1:7890"},
		{server: "ftp=1.1.1.1:21", scheme: "https", want: ""},
		{server: "  ", scheme: "https", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.server+" "+tt.scheme, func(t *testing.T) {
			proxyURL, err := parseProxyServer(tt.server, tt.scheme)
			if err != nil {
				t.Fatalf("parseProxyServer failed: %v", err)
			}
			if tt.want == "" {
				if proxyURL != nil {
					t.Fatalf("expected no proxy, got %s", proxyURL)
				}
				return
			}
			if proxyURL == nil || proxyURL.String() != tt.want {
				t.Fatalf("expected proxy %s, got %v", tt.want, proxyURL)
			}
		})
	}
}

// clearProxyEnv makes a test start from a direct download, whatever the
// machine running the tests is configured with.
func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"} {
		t.Setenv(name, "")
	}
}

// stubSystemProxy replaces the system settings for the duration of the test.
func stubSystemProxy(t *testing.T, lookup func(string) (*url.URL, error)) {
	t.Helper()
	previous := readSystemProxy
	readSystemProxy = lookup
	t.Cleanup(func() { readSystemProxy = previous })
}

// unreachableURL returns an http url of this machine that nothing listens on,
// outside the loopback range so proxies are not exempted for it: a direct
// download from it is refused at once, without DNS or the outside network.
func unreachableURL(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("list interface addresses failed: %v", err)
	}
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		if ip := ipNet.IP.To4(); ip != nil && !ip.IsLoopback() {
			return "http://" + net.JoinHostPort(ip.String(), "1") + "/subscribe"
		}
	}
	t.Skip("no non-loopback address to connect to")
	return ""
}

// servingProxy is a proxy that answers the download of target itself with a
// clash config, so the nodes can only come through the proxy.
func servingProxy(t *testing.T, target string, proxied *atomic.Int32) *httptest.Server {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		if r.URL.String() != target {
			http.Error(w, "expected the proxy to receive the absolute url", http.StatusBadRequest)
			return
		}
		io.WriteString(w, clashConfig)
	}))
	t.Cleanup(proxy.Close)
	return proxy
}

func TestConfigDownloadHonoursEnvironmentProxy(t *testing.T) {
	target := unreachableURL(t)
	clearProxyEnv(t)

	var proxied atomic.Int32
	t.Setenv("HTTP_PROXY", servingProxy(t, target, &proxied).URL)
	stubSystemProxy(t, func(string) (*url.URL, error) {
		t.Error("the system proxy must not be consulted when the environment decides")
		return nil, nil
	})

	st := newLoadTester(t, target, ".+")
	proxies, _, err := st.LoadProxies()
	if err != nil {
		t.Fatalf("LoadProxies failed: %v", err)
	}
	if _, ok := proxies["ss"]; !ok {
		t.Fatalf("expected the proxies downloaded through the environment proxy, got %q", proxyNames(proxies))
	}
	if count := proxied.Load(); count != 1 {
		t.Fatalf("expected the download to go through the environment proxy once, got %d", count)
	}
}

func TestSystemProxyIsSkippedForLoopbackAndWhenDisabled(t *testing.T) {
	clearProxyEnv(t)
	listening := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(listening.Close)
	stubSystemProxy(t, func(string) (*url.URL, error) { return url.Parse(listening.URL) })

	resolver := newConfigProxyResolver()
	loopback, _ := url.Parse("http://127.0.0.1:8080/config")
	if proxyURL := resolver.systemProxy(loopback); proxyURL != nil {
		t.Fatalf("expected loopback to be fetched directly, got %s", proxyURL)
	}
	external, _ := url.Parse("https://example.com/config")
	if proxyURL := resolver.systemProxy(external); proxyURL == nil {
		t.Fatal("expected the listening system proxy to be available for external urls")
	}

	t.Setenv("NO_PROXY", "*")
	resolver = newConfigProxyResolver()
	if proxyURL := resolver.systemProxy(external); proxyURL != nil {
		t.Fatalf("expected NO_PROXY=* to disable every proxy, got %s", proxyURL)
	}
	if resolver.inUse(external) {
		t.Fatal("expected no proxy to be in use with NO_PROXY=*")
	}

	t.Setenv("NO_PROXY", "")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	resolver = newConfigProxyResolver()
	if proxyURL := resolver.systemProxy(external); proxyURL != nil {
		t.Fatalf("expected the environment proxy to decide instead of the system one, got %s", proxyURL)
	}
	if !resolver.inUse(external) {
		t.Fatal("expected the environment proxy to count as in use")
	}
}

func TestConfigDownloadRetriesThroughSystemProxy(t *testing.T) {
	target := unreachableURL(t)
	clearProxyEnv(t)

	var proxied atomic.Int32
	systemProxy := servingProxy(t, target, &proxied)
	stubSystemProxy(t, func(string) (*url.URL, error) { return url.Parse(systemProxy.URL) })

	st := newLoadTester(t, target, ".+")
	proxies, warnings, err := st.LoadProxies()
	if err != nil {
		t.Fatalf("LoadProxies failed: %v", err)
	}
	if _, ok := proxies["ss"]; !ok {
		t.Fatalf("expected the proxies downloaded through the system proxy, got %q", proxyNames(proxies))
	}
	if count := proxied.Load(); count != 1 {
		t.Fatalf("expected the download to be retried through the system proxy once, got %d", count)
	}
	assertWarnings(t, warnings, []string{
		"skip proxy broken: unsupport proxy type: no-such-type",
		"skip proxy ss: duplicate name",
	})
}

func TestConfigDownloadReportsBothFailures(t *testing.T) {
	target := unreachableURL(t)
	clearProxyEnv(t)

	// A proxy that accepts the connection but drops it without an answer.
	dropping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(dropping.Close)
	proxyURL, err := url.Parse(dropping.URL)
	if err != nil {
		t.Fatalf("parse proxy url failed: %v", err)
	}
	stubSystemProxy(t, func(string) (*url.URL, error) { return proxyURL, nil })

	st := newLoadTester(t, target, ".+")
	proxies, warnings, err := st.LoadProxies()
	if err != nil {
		t.Fatalf("LoadProxies failed: %v", err)
	}
	if len(proxies) != 0 {
		t.Fatalf("expected no proxies, got %q", proxyNames(proxies))
	}
	if len(warnings) != 1 {
		t.Fatalf("expected exactly 1 warning, got %q", warnings)
	}
	if !strings.HasPrefix(warnings[0], "failed to load config "+target+": Get \""+target+"\": ") {
		t.Fatalf("expected the direct failure to be reported, got %q", warnings[0])
	}
	want := "(also tried through the system proxy " + proxyURL.Host + ": "
	if !strings.Contains(warnings[0], want) {
		t.Fatalf("expected both failures to be reported, got %q", warnings[0])
	}
}

func TestConfigDownloadSkipsUnreachableSystemProxy(t *testing.T) {
	target := unreachableURL(t)
	clearProxyEnv(t)
	// Nothing listens on port 1, so the probe must report the proxy as down.
	stubSystemProxy(t, func(string) (*url.URL, error) { return url.Parse("http://127.0.0.1:1") })

	st := newLoadTester(t, target, ".+")
	proxies, warnings, err := st.LoadProxies()
	if err != nil {
		t.Fatalf("LoadProxies failed: %v", err)
	}
	if len(proxies) != 0 {
		t.Fatalf("expected no proxies, got %q", proxyNames(proxies))
	}
	if len(warnings) != 2 {
		t.Fatalf("expected the failure and the proxy note, got %q", warnings)
	}
	if !strings.HasPrefix(warnings[0], "failed to load config "+target+": Get \""+target+"\": ") {
		t.Fatalf("expected the direct failure to be reported, got %q", warnings[0])
	}
	if !strings.HasSuffix(warnings[0], "(if this url is only reachable through a proxy, set HTTPS_PROXY, or turn on the proxy client's system proxy or TUN mode)") {
		t.Fatalf("expected a hint about proxies, got %q", warnings[0])
	}
	if warnings[1] != "the system proxy 127.0.0.1:1 is not reachable, so it was not used" {
		t.Fatalf("expected the unreachable proxy to be reported, got %q", warnings[1])
	}
}

func TestNameBlocked(t *testing.T) {
	keywords := []string{"rate", "x1"}
	if nameBlocked("Premium|IEPL|01", keywords) {
		t.Fatal("expected an unrelated name not to be blocked")
	}
	if !nameBlocked("Premium|多倍率|X1|01", keywords) {
		t.Fatal("expected a name containing a keyword to be blocked")
	}
	if nameBlocked("anything", nil) {
		t.Fatal("expected no blocking without keywords")
	}
}
