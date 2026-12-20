package speedtester

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpproxy"
)

const (
	// configFetchTimeout bounds a single config download, http.DefaultClient
	// would otherwise wait forever.
	configFetchTimeout = 30 * time.Second
	// proxyProbeTimeout bounds the check that the system proxy is listening.
	proxyProbeTimeout = 2 * time.Second
)

// readSystemProxy is the platform lookup for the system proxy, kept in a
// variable so tests can stand in for the system settings.
var readSystemProxy = systemProxyFor

// configProxyFunc is the signature http.Transport expects to resolve a proxy,
// the same one httpproxy uses for the environment variables.
type configProxyFunc func(*url.URL) (*url.URL, error)

// configProxyResolver decides which proxy a config download may go through.
//
// Downloads go direct unless the HTTPS_PROXY/HTTP_PROXY environment variables
// say otherwise, which is what the kernel does too. When a direct download
// fails and the system is configured with a proxy, the download is retried
// through it, as some urls are only reachable that way. Only config downloads
// honour proxies, the speed tests themselves always dial through the node
// under test (see createClient).
type configProxyResolver struct {
	envProxy configProxyFunc
	mu       sync.Mutex
	probed   map[string]bool // system proxies already probed by host, value is whether they listen
	notes    []string        // problems met while resolving, drained by the loader
}

func newConfigProxyResolver() *configProxyResolver {
	return &configProxyResolver{
		envProxy: httpproxy.FromEnvironment().ProxyFunc(),
		probed:   make(map[string]bool),
	}
}

// newConfigHTTPClient builds the client for the first download attempt.
func newConfigHTTPClient(resolver *configProxyResolver) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		return resolver.envProxy(req.URL)
	}
	return &http.Client{
		Timeout:   configFetchTimeout,
		Transport: transport,
	}
}

// systemProxyClient builds a client that downloads through the given proxy.
func (st *SpeedTester) systemProxyClient(proxyURL *url.URL) *http.Client {
	transport := st.httpClient.Transport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxyURL)
	return &http.Client{
		Timeout:   configFetchTimeout,
		Transport: transport,
	}
}

// systemProxy returns the proxy the system is configured with for target, or
// nil when there is none, when it is not listening, or when the environment
// variables already decide how the url is downloaded. Local hosts are never
// reached through it, the same exemption the environment variables get.
func (p *configProxyResolver) systemProxy(target *url.URL) *url.URL {
	if proxyURL, _ := p.envProxy(target); proxyURL != nil {
		return nil
	}
	if proxyDisabledByEnv() || isLoopbackHost(target.Hostname()) {
		return nil
	}
	proxyURL, err := readSystemProxy(target.Scheme)
	if err != nil {
		p.note("ignored the system proxy setting: %v", err)
		return nil
	}
	if proxyURL == nil || !p.alive(proxyURL) {
		return nil
	}
	return proxyURL
}

// inUse reports whether a proxy is available to download target.
func (p *configProxyResolver) inUse(target *url.URL) bool {
	proxyURL, _ := p.envProxy(target)
	return proxyURL != nil || p.systemProxy(target) != nil
}

// alive reports whether the system proxy is listening, so a setting left
// behind by an exited proxy client is not retried through.
func (p *configProxyResolver) alive(proxyURL *url.URL) bool {
	p.mu.Lock()
	alive, probed := p.probed[proxyURL.Host]
	p.mu.Unlock()
	if probed {
		return alive
	}

	conn, err := net.DialTimeout("tcp", proxyURL.Host, proxyProbeTimeout)
	if err == nil {
		conn.Close()
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.probed[proxyURL.Host] = err == nil
	if err != nil {
		p.notes = append(p.notes, fmt.Sprintf("the system proxy %s is not reachable, so it was not used", proxyURL.Host))
		return false
	}
	return true
}

func (p *configProxyResolver) note(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.notes = append(p.notes, fmt.Sprintf(format, args...))
}

// takeNotes returns and clears the problems met while resolving proxies.
func (p *configProxyResolver) takeNotes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	notes := p.notes
	p.notes = nil
	return notes
}

// proxyDisabledByEnv reports whether NO_PROXY was set to disable every proxy,
// which is the only way to opt out of the system proxy.
func proxyDisabledByEnv() bool {
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if strings.TrimSpace(os.Getenv(name)) == "*" {
			return true
		}
	}
	return false
}

// isLoopbackHost reports whether the host is the local machine, which is
// never reached through the system proxy, the same exemption the environment
// variables get.
func isLoopbackHost(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

// parseProxyServer turns Windows' ProxyServer setting into the proxy url used
// for scheme, or nil when the setting does not cover that scheme. The value is
// either a single "host:port" that applies to every protocol, or per protocol
// entries such as "http=127.0.0.1:7890;https=127.0.0.1:7890;socks=127.0.0.1:7890".
func parseProxyServer(server, scheme string) (*url.URL, error) {
	address, entry := "", ""
	perProtocol := make(map[string]string)
	for _, item := range strings.FieldsFunc(server, func(r rune) bool { return r == ';' || r == ' ' || r == '\t' }) {
		if name, value, found := strings.Cut(item, "="); found {
			perProtocol[strings.ToLower(strings.TrimSpace(name))] = strings.TrimSpace(value)
			continue
		}
		address = item
	}
	if len(perProtocol) > 0 {
		for _, candidate := range proxyCandidates(scheme) {
			if perProtocol[candidate] != "" {
				address, entry = perProtocol[candidate], candidate
				break
			}
		}
	}
	if address == "" {
		return nil, nil
	}
	// An entry such as "https=" names the urls a proxy carries, not how to reach
	// it: the proxy itself speaks http unless it is the socks one or its address
	// says otherwise.
	protocol := "http"
	if strings.HasPrefix(entry, "socks") {
		protocol = "socks5"
	}
	if i := strings.Index(address, "://"); i >= 0 {
		protocol, address = address[:i], address[i+3:]
	}
	if _, _, err := net.SplitHostPort(address); err != nil {
		address = net.JoinHostPort(address, defaultProxyPort(protocol))
	}
	return url.Parse(protocol + "://" + address)
}

// proxyCandidates lists the ProxyServer entries usable for scheme, most
// specific first: an http proxy can CONNECT for https as well and a socks
// proxy carries both.
func proxyCandidates(scheme string) []string {
	candidates := []string{scheme}
	if scheme == "https" {
		candidates = append(candidates, "http")
	}
	return append(candidates, "socks")
}

func defaultProxyPort(protocol string) string {
	switch protocol {
	case "https":
		return "443"
	case "socks5":
		return "1080"
	}
	return "80"
}
