package speedtester

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/faceair/clash-speedtest/unlock"
	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/adapter/provider"
	"github.com/metacubex/mihomo/common/convert"
	"github.com/metacubex/mihomo/common/structure"
	"github.com/metacubex/mihomo/constant"
	"gopkg.in/yaml.v2"
)

type Config struct {
	ConfigPaths      string
	FilterRegex      string
	BlockRegex       string
	ServerURL        string
	DownloadSize     int
	UploadSize       int
	Timeout          time.Duration
	Concurrent       int
	Parallel         int
	MaxLatency       time.Duration
	MaxPacketLoss    float64
	MinDownloadSpeed float64
	MinUploadSpeed   float64
	Mode             SpeedMode
	OutputPath       string
	UserAgent        string // optional; empty means use default (mihomo kernel UA)
	UnlockPlatforms  []unlock.Platform
	UnlockTimeout    time.Duration
}

const (
	latencyProbeCount        = 6
	latencyProbeInterval     = 100 * time.Millisecond
	latencyProbeMaxTimeout   = 3 * time.Second
	latencyEarlyStopFailures = 3
	defaultUnlockTimeout     = 5 * time.Second
)

type serverMode int

const (
	serverModeDownloadServer serverMode = iota
	serverModeDirectDownload
)

// MihomoVersion reports the version of the bundled mihomo core. The core's own
// constant.Version is only a placeholder that its release build replaces, so
// the version of the module linked into this binary is the reliable source.
func MihomoVersion() string {
	buildInfo, ok := debug.ReadBuildInfo()
	if !ok {
		return constant.Version
	}
	for _, dep := range buildInfo.Deps {
		if dep.Path != "github.com/metacubex/mihomo" {
			continue
		}
		if dep.Replace != nil {
			dep = dep.Replace
		}
		return strings.TrimPrefix(dep.Version, "v")
	}
	return constant.Version
}

// defaultFetchConfigUA returns the User-Agent the mihomo kernel itself sends
// when it downloads a config, "clash.meta/" followed by its version (see the
// default of global-ua in the kernel). Subscription servers pick the format,
// and some the compatible nodes, from the client identity in it, so an
// identity of this tool's own invention gets rejected.
func defaultFetchConfigUA() string {
	return "clash.meta/" + MihomoVersion()
}

func (st *SpeedTester) fetchConfigUA() string {
	if st.config.UserAgent != "" {
		return st.config.UserAgent
	}
	return defaultFetchConfigUA()
}

// fetchedConfig is the content of a config together with the response details
// needed to explain why nothing could be parsed out of it.
type fetchedConfig struct {
	body        []byte
	status      string // http status line, empty for local files
	contentType string
}

// httpStatusError marks a config download rejected because of its http status,
// as opposed to a network failure. The excerpt quotes the server's explanation.
type httpStatusError struct {
	url     string
	code    int
	status  string
	excerpt string
}

func (e *httpStatusError) Error() string {
	message := fmt.Sprintf("fetch %s failed: unexpected http status %s", e.url, e.status)
	if e.excerpt != "" {
		message += ", response: " + e.excerpt
	}
	return message
}

const (
	// maxErrorExcerptBytes bounds how much of an error response is read and
	// maxErrorExcerptRunes how much of it is quoted.
	maxErrorExcerptBytes = 2048
	maxErrorExcerptRunes = 200
)

var (
	htmlTagRegexp     = regexp.MustCompile(`<[^>]*>`)
	jsonUnicodeRegexp = regexp.MustCompile(`\\u[0-9a-fA-F]{4}`)
)

// errorExcerpt quotes the start of an error response so the server's own
// explanation, often the only hint about what it dislikes, shows up in the
// warning. Markup and layout are dropped to keep it readable on one line.
func errorExcerpt(body []byte) string {
	text := htmlTagRegexp.ReplaceAllString(string(body), " ")
	text = jsonUnicodeRegexp.ReplaceAllStringFunc(text, func(escape string) string {
		code, _ := strconv.ParseUint(escape[2:], 16, 32)
		return string(rune(code))
	})
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > maxErrorExcerptRunes {
		text = string(runes[:maxErrorExcerptRunes]) + "..."
	}
	return text
}

func (st *SpeedTester) fetchHTTPConfig(targetURL string) (*fetchedConfig, error) {
	req, err := http.NewRequest(http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", st.fetchConfigUA())
	resp, err := st.httpClient.Do(req)
	if err != nil {
		if resp, err = st.fetchViaSystemProxy(req, err); err != nil {
			return nil, err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		excerpt, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorExcerptBytes))
		return nil, &httpStatusError{
			url:     targetURL,
			code:    resp.StatusCode,
			status:  resp.Status,
			excerpt: errorExcerpt(excerpt),
		}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response of %s failed: %w", targetURL, err)
	}
	return &fetchedConfig{
		body:        body,
		status:      resp.Status,
		contentType: resp.Header.Get("Content-Type"),
	}, nil
}

// fetchViaSystemProxy retries a failed download through the proxy the system
// is configured with, as some urls are only reachable that way. It returns the
// original failure when there is no such proxy, and both failures when the
// proxy does not help either.
func (st *SpeedTester) fetchViaSystemProxy(req *http.Request, directErr error) (*http.Response, error) {
	proxyURL := st.configProxy.systemProxy(req.URL)
	if proxyURL == nil {
		return nil, directErr
	}
	log.Printf("direct download failed (%v), retrying through the system proxy %s", directErr, proxyURL.Host)

	client := st.systemProxyClient(proxyURL)
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w (also tried through the system proxy %s: %v)", directErr, proxyURL.Host, err)
	}
	return resp, nil
}

type serverTarget struct {
	mode        serverMode
	baseURL     string
	downloadURL string
}

type dialGate struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func (g *dialGate) enter() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return false
	}
	g.wg.Add(1)
	g.mu.Unlock()
	return true
}

func (g *dialGate) leave() {
	if g != nil {
		g.wg.Done()
	}
}

func (g *dialGate) closeAndWait() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.wg.Wait()
}

type SpeedTester struct {
	config        *Config
	configProxy   *configProxyResolver
	httpClient    *http.Client // used to download configs, see newConfigHTTPClient
	serverMode    serverMode
	serverBaseURL string
	downloadURL   string
	mode          SpeedMode
}

func New(config *Config) (*SpeedTester, error) {
	if config.Concurrent <= 0 {
		config.Concurrent = 1
	}
	if config.Parallel <= 0 {
		config.Parallel = 1
	}
	if config.UnlockTimeout <= 0 {
		config.UnlockTimeout = defaultUnlockTimeout
	}
	if config.DownloadSize < 0 {
		config.DownloadSize = 100 * 1024 * 1024
	}
	if config.UploadSize < 0 {
		config.UploadSize = 10 * 1024 * 1024
	}
	mode := config.Mode
	if mode == "" {
		mode = SpeedModeDownload
	}
	target, err := resolveServerTarget(config.ServerURL)
	if err != nil {
		return nil, err
	}
	if mode == SpeedModeFull && config.UploadSize <= 0 {
		return nil, fmt.Errorf("upload size must be positive when speed mode is %s", mode)
	}
	if target.mode == serverModeDirectDownload && mode == SpeedModeFull {
		mode = SpeedModeDownload
	}
	config.Mode = mode
	configProxy := newConfigProxyResolver()
	return &SpeedTester{
		config:        config,
		configProxy:   configProxy,
		httpClient:    newConfigHTTPClient(configProxy),
		serverMode:    target.mode,
		serverBaseURL: target.baseURL,
		downloadURL:   target.downloadURL,
		mode:          mode,
	}, nil
}

func (st *SpeedTester) Mode() SpeedMode {
	return st.mode
}

func resolveServerTarget(rawURL string) (*serverTarget, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("server url is empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("parse server url %q failed: %w", rawURL, err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("server url %q must include scheme and host", rawURL)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("server url %q must use http or https scheme, got %q", rawURL, parsed.Scheme)
	}
	path := strings.TrimSpace(parsed.Path)
	hasPath := strings.Trim(path, "/") != ""
	hasQuery := parsed.RawQuery != ""
	hasFragment := parsed.Fragment != ""
	if !hasPath && !hasQuery && !hasFragment {
		return &serverTarget{
			mode:    serverModeDownloadServer,
			baseURL: strings.TrimRight(trimmed, "/"),
		}, nil
	}
	return &serverTarget{
		mode:        serverModeDirectDownload,
		downloadURL: trimmed,
	}, nil
}

type CProxy struct {
	constant.Proxy
	Config map[string]any
	dns    *proxyDNS
}

type RawConfig struct {
	Providers map[string]map[string]any `yaml:"proxy-providers"`
	Proxies   []map[string]any          `yaml:"proxies"`
}

// warningList collects the non fatal problems met while loading configs.
type warningList struct {
	items []string
}

func (w *warningList) add(format string, args ...any) {
	w.items = append(w.items, fmt.Sprintf(format, args...))
}

// LoadProxies collects the proxies to test from every configured source.
//
// Problems that only affect part of a source, such as a node the kernel cannot
// parse, are reported as warnings instead of aborting the load. err is reserved
// for mistakes that make loading impossible, like an invalid -f regex.
func (st *SpeedTester) LoadProxies() (map[string]*CProxy, []string, error) {
	filterRegexp, err := regexp.Compile(st.config.FilterRegex)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid filter regex %q: %w", st.config.FilterRegex, err)
	}

	allProxies := make(map[string]*CProxy)
	warnings := &warningList{}
	for configPath := range strings.SplitSeq(st.config.ConfigPaths, ",") {
		for name, proxy := range st.loadConfig(configPath, warnings) {
			if _, exist := allProxies[name]; !exist {
				allProxies[name] = proxy
			}
		}
	}
	warnings.items = append(warnings.items, st.configProxy.takeNotes()...)

	var blockKeywords []string
	for _, keyword := range strings.Split(st.config.BlockRegex, "|") {
		if keyword = strings.ToLower(strings.TrimSpace(keyword)); keyword != "" {
			blockKeywords = append(blockKeywords, keyword)
		}
	}

	filteredProxies := make(map[string]*CProxy)
	for name, proxy := range allProxies {
		if !nameBlocked(name, blockKeywords) && filterRegexp.MatchString(name) {
			filteredProxies[name] = proxy
		}
	}
	if len(filteredProxies) == 0 && len(allProxies) > 0 {
		warnings.add("the filters -f %q and -b %q match none of the %d loaded proxies", st.config.FilterRegex, st.config.BlockRegex, len(allProxies))
	}
	return deduplicateProxies(filteredProxies), warnings.items, nil
}

// loadConfig loads the proxies declared by one entry of ConfigPaths, which is a
// local file or an http(s) url.
func (st *SpeedTester) loadConfig(configPath string, warnings *warningList) map[string]*CProxy {
	configPath = strings.TrimSpace(configPath)
	fetched, err := st.readConfig(configPath)
	if err != nil {
		warnings.add("failed to load config %s: %v%s", configPath, err, st.fetchHint(configPath, err))
		return nil
	}

	rawCfg, converted, err := parseConfig(configPath, fetched)
	if err != nil {
		warnings.add("%v", err)
		return nil
	}
	if converted {
		warnings.add("config %s is not clash yaml, its share links were parsed instead", configPath)
	}

	var configDNS *proxyDNS
	if !converted {
		configDNS, err = newProxyDNS(fetched.body)
		if err != nil {
			log.Printf("failed to initialize dns config for %s: %s, fallback to system dns", configPath, err)
			configDNS = nil
		}
	}

	proxies := make(map[string]*CProxy)
	addProxies(rawCfg.Proxies, configDNS, proxies, warnings)
	st.addProviderProxies(rawCfg.Providers, configDNS, proxies, warnings)
	return proxies
}

// readConfig loads one config source, a local file or an http(s) url.
func (st *SpeedTester) readConfig(configPath string) (*fetchedConfig, error) {
	if strings.HasPrefix(configPath, "http") {
		return st.fetchHTTPConfig(configPath)
	}
	body, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	return &fetchedConfig{body: body}, nil
}

// fetchHint names the usual cause of a failed config download so the warning
// also says what to do about it.
func (st *SpeedTester) fetchHint(configPath string, err error) string {
	if !strings.HasPrefix(configPath, "http") {
		return ""
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		switch statusErr.code {
		case http.StatusForbidden, http.StatusNotAcceptable, http.StatusUnsupportedMediaType,
			http.StatusUnprocessableEntity, http.StatusUpgradeRequired:
			// Subscription servers choose the format, and some the compatible
			// nodes, from the client identity in the User-Agent.
			return " (the server picks the format and the nodes from the User-Agent, pass a current client one with -ua, e.g. mihomo/" + MihomoVersion() + ")"
		}
		return ""
	}
	target, parseErr := url.Parse(configPath)
	if parseErr != nil || st.configProxy.inUse(target) {
		return ""
	}
	return " (if this url is only reachable through a proxy, set HTTPS_PROXY, or turn on the proxy client's system proxy or TUN mode)"
}

// parseConfig extracts the proxy declarations from one config document.
//
// The document is normally Clash YAML, but subscriptions frequently answer with
// a base64 list of share links instead, so that format is accepted too, the
// same way mihomo's own proxy provider parser does. Content of the document is
// never reported: it holds node credentials.
func parseConfig(configPath string, fetched *fetchedConfig) (rawCfg *RawConfig, converted bool, err error) {
	rawCfg = &RawConfig{Proxies: []map[string]any{}}
	yamlErr := yaml.Unmarshal(fetched.body, rawCfg)
	if yamlErr == nil {
		if len(rawCfg.Proxies) > 0 || len(rawCfg.Providers) > 0 {
			return rawCfg, false, nil
		}
		keys := "none"
		if topLevel := topLevelKeys(fetched.body); len(topLevel) > 0 {
			keys = strings.Join(topLevel, ", ")
		}
		return nil, false, fmt.Errorf("no proxies found in config %s (%s, top-level keys: %s)", configPath, describeConfigBody(fetched), keys)
	}
	proxies, convertErr := convert.ConvertsV2Ray(fetched.body)
	if convertErr != nil {
		return nil, false, fmt.Errorf("unable to parse config %s as clash yaml (%v) or as share links, %s", configPath, yamlErr, describeConfigBody(fetched))
	}
	return &RawConfig{Proxies: proxies}, true, nil
}

// describeConfigBody summarises what a config source returned without quoting
// its content.
func describeConfigBody(fetched *fetchedConfig) string {
	size := fmt.Sprintf("%d bytes", len(fetched.body))
	if len(fetched.body) == 0 {
		size += " (empty)"
	}
	if fetched.status == "" {
		return "local file, " + size
	}
	if fetched.contentType != "" {
		size += ", content-type " + fetched.contentType
	}
	return "http " + fetched.status + ", " + size
}

// topLevelKeys lists the keys of a YAML or JSON document so an unexpected
// config can be recognised without printing its content.
func topLevelKeys(body []byte) []string {
	document := make(map[string]any)
	if err := yaml.Unmarshal(body, &document); err != nil {
		return nil
	}
	keys := make([]string, 0, len(document))
	for key := range document {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// addProxies parses the entries of a proxies list into proxies. Entries the
// kernel cannot parse are skipped with a warning, so a single broken node does
// not hide the rest of a subscription.
func addProxies(proxyConfigs []map[string]any, configDNS *proxyDNS, proxies map[string]*CProxy, warnings *warningList) {
	for i, proxyConfig := range proxyConfigs {
		name, _ := proxyConfig["name"].(string)
		if name == "" {
			name = fmt.Sprintf("proxy %d", i)
		}
		proxy, err := adapter.ParseProxy(proxyConfig)
		if err != nil {
			warnings.add("skip proxy %s: %v", name, err)
			continue
		}
		if !isTestableProxy(proxy) {
			continue
		}
		if _, exist := proxies[proxy.Name()]; exist {
			warnings.add("skip proxy %s: duplicate name", proxy.Name())
			continue
		}
		normalizeProxyServer(proxyConfig)
		proxies[proxy.Name()] = &CProxy{Proxy: proxy, Config: proxyConfig, dns: configDNS}
	}
}

// addProviderProxies adds the nodes of every proxy provider in the config.
// The kernel fetches and filters the provider, then its document is fetched
// again to recover the raw entries needed for the output file.
func (st *SpeedTester) addProviderProxies(providersConfig map[string]map[string]any, configDNS *proxyDNS, proxies map[string]*CProxy, warnings *warningList) {
	for name, config := range providersConfig {
		if name == provider.ReservedName {
			warnings.add("skip proxy provider %s: the name is reserved by the kernel", name)
			continue
		}
		pd, err := provider.ParseProxyProvider(name, config, nil)
		if err != nil {
			warnings.add("skip proxy provider %s: %v", name, err)
			continue
		}
		if err := pd.Initial(); err != nil {
			warnings.add("skip proxy provider %s: %v", name, err)
			continue
		}

		providerProxies := make(map[string]map[string]any)
		if providerURL, _ := config["url"].(string); providerURL != "" {
			fetched, err := st.fetchHTTPConfig(providerURL)
			if err != nil {
				warnings.add("skip proxy provider %s: %v%s", name, err, st.fetchHint(providerURL, err))
				continue
			}
			rawCfg, _, err := parseConfig(providerURL, fetched)
			if err != nil {
				warnings.add("skip proxy provider %s: %v", name, err)
				continue
			}
			for _, providerProxy := range rawCfg.Proxies {
				if providerProxy["name"] == nil || providerProxy["server"] == nil {
					continue
				}
				if providerName, ok := providerProxy["name"].(string); ok {
					providerProxies[providerName] = providerProxy
				}
			}
		}
		for _, proxy := range pd.Proxies() {
			if !isTestableProxy(proxy) {
				continue
			}
			key := fmt.Sprintf("[%s] %s", name, proxy.Name())
			if _, exist := proxies[key]; exist {
				warnings.add("skip proxy %s: duplicate name", key)
				continue
			}
			providerConfig := providerProxies[proxy.Name()]
			normalizeProxyServer(providerConfig)
			proxies[key] = &CProxy{Proxy: proxy, Config: providerConfig, dns: configDNS}
		}
	}
}

// isTestableProxy reports whether a parsed proxy is a real outbound node.
// Everything the kernel can parse is testable except its built-in adapters, so
// outbound types added by newer kernels are supported automatically.
func isTestableProxy(proxy constant.Proxy) bool {
	switch proxy.Type() {
	case constant.Direct, constant.Reject, constant.RejectDrop, constant.Compatible,
		constant.Pass, constant.PassRule, constant.Rematch, constant.Dns:
		return false
	}
	return true
}

func normalizeProxyServer(proxyConfig map[string]any) {
	if server, ok := proxyConfig["server"].(string); ok {
		proxyConfig["server"] = convertMappedIPv6ToIPv4(server)
	}
}

// nameBlocked reports whether a proxy name contains one of the -b keywords.
func nameBlocked(name string, blockKeywords []string) bool {
	lowerName := strings.ToLower(name)
	for _, keyword := range blockKeywords {
		if strings.Contains(lowerName, keyword) {
			return true
		}
	}
	return false
}

func deduplicateProxies(proxies map[string]*CProxy) map[string]*CProxy {
	if len(proxies) < 2 {
		return proxies
	}

	deduplicated := make(map[string]*CProxy, len(proxies))
	seen := make(map[proxyDedupKey]struct{}, len(proxies))
	for name, proxy := range proxies {
		key, ok := buildProxyDedupKey(proxy)
		if ok {
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
		}
		deduplicated[name] = proxy
	}
	return deduplicated
}

type proxyDedupKey struct {
	serverPort    string
	socksUsername string
}

func buildProxyDedupKey(proxy *CProxy) (proxyDedupKey, bool) {
	if proxy == nil || proxy.Config == nil {
		return proxyDedupKey{}, false
	}
	serverValue, serverOK := proxy.Config["server"]
	portValue, portOK := proxy.Config["port"]
	if !serverOK || !portOK {
		return proxyDedupKey{}, false
	}
	server := strings.TrimSpace(fmt.Sprintf("%v", serverValue))
	if server == "" {
		return proxyDedupKey{}, false
	}
	port := strings.TrimSpace(fmt.Sprintf("%v", portValue))
	if port == "" {
		return proxyDedupKey{}, false
	}

	key := proxyDedupKey{serverPort: fmt.Sprintf("%s:%s", server, port)}
	if proxyType, _ := proxy.Config["type"].(string); strings.EqualFold(proxyType, "socks5") {
		// A SOCKS5 listener can route different usernames to different nodes.
		var auth struct {
			Username string `proxy:"username,omitempty"`
		}
		decoder := structure.NewDecoder(structure.Option{TagName: "proxy", WeaklyTypedInput: true})
		if err := decoder.Decode(proxy.Config, &auth); err != nil {
			return proxyDedupKey{}, false
		}
		key.socksUsername = auth.Username
	}
	return key, true
}

func (st *SpeedTester) TestProxies(proxies map[string]*CProxy, tester func(result *Result)) {
	st.TestProxiesUntil(proxies, func(result *Result) bool {
		tester(result)
		return true
	})
}

type namedProxy struct {
	name  string
	proxy *CProxy
}

type dnsBatch struct {
	dns   *proxyDNS
	items []namedProxy
}

func groupProxiesByDNS(proxies map[string]*CProxy) []dnsBatch {
	names := make([]string, 0, len(proxies))
	for name := range proxies {
		names = append(names, name)
	}
	sort.Strings(names)

	batches := make([]dnsBatch, 0, 1)
	for _, name := range names {
		proxy := proxies[name]
		var dns *proxyDNS
		if proxy != nil {
			dns = proxy.dns
		}
		if len(batches) == 0 || batches[len(batches)-1].dns != dns {
			batches = append(batches, dnsBatch{dns: dns})
		}
		last := &batches[len(batches)-1]
		last.items = append(last.items, namedProxy{name: name, proxy: proxy})
	}
	return batches
}

func (st *SpeedTester) TestProxiesUntil(proxies map[string]*CProxy, tester func(result *Result) bool) {
	if len(proxies) == 0 {
		return
	}
	parallel := st.config.Parallel
	if parallel <= 0 {
		parallel = 1
	}
	for _, batch := range groupProxiesByDNS(proxies) {
		if !st.runDNSBatch(batch, parallel, tester) {
			return
		}
	}
}

func (st *SpeedTester) runDNSBatch(batch dnsBatch, parallel int, tester func(result *Result) bool) bool {
	// mihomo resolves proxy hostnames through global resolver slots, so we apply
	// each config's DNS once per batch and run concurrent workers only within it.
	proxyDNSMu.Lock()
	batch.dns.apply()
	gate := &dialGate{}
	defer func() {
		gate.closeAndWait()
		(*proxyDNS)(nil).apply()
		proxyDNSMu.Unlock()
	}()

	if parallel <= 1 || len(batch.items) <= 1 {
		for _, item := range batch.items {
			if !tester(st.testProxyCtx(context.Background(), item.name, item.proxy, gate)) {
				return false
			}
		}
		return true
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type probeOutcome struct {
		idx    int
		result *Result
	}
	workerCount := min(parallel, len(batch.items))
	outcomes := make(chan probeOutcome, workerCount)
	results := make([]*Result, len(batch.items))
	ready := make([]bool, len(batch.items))
	nextDispatch := 0
	nextEmit := 0
	inFlight := 0
	stopped := false

	dispatch := func() {
		limit := min(len(batch.items), nextEmit+workerCount)
		for !stopped && inFlight < workerCount && nextDispatch < limit {
			idx := nextDispatch
			item := batch.items[idx]
			nextDispatch++
			inFlight++
			go func() {
				outcomes <- probeOutcome{idx: idx, result: st.testProxyCtx(ctx, item.name, item.proxy, gate)}
			}()
		}
	}

	dispatch()
	for inFlight > 0 {
		ev := <-outcomes
		inFlight--
		results[ev.idx] = ev.result
		ready[ev.idx] = true
		for !stopped && nextEmit < len(batch.items) && ready[nextEmit] {
			res := results[nextEmit]
			nextEmit++
			if !tester(res) {
				stopped = true
				cancel()
			}
		}
		dispatch()
	}
	return !stopped
}

func (st *SpeedTester) TestProxy(name string, proxy *CProxy) *Result {
	proxyDNSMu.Lock()
	var dns *proxyDNS
	if proxy != nil {
		dns = proxy.dns
	}
	dns.apply()
	gate := &dialGate{}
	defer func() {
		gate.closeAndWait()
		(*proxyDNS)(nil).apply()
		proxyDNSMu.Unlock()
	}()
	return st.testProxyCtx(context.Background(), name, proxy, gate)
}

type Result struct {
	ProxyName     string              `json:"proxy_name"`
	ProxyType     string              `json:"proxy_type"`
	ProxyConfig   map[string]any      `json:"proxy_config"`
	Latency       time.Duration       `json:"latency"`
	LatencyError  string              `json:"latency_error,omitempty"`
	Jitter        time.Duration       `json:"jitter"`
	PacketLoss    float64             `json:"packet_loss"`
	DownloadSize  float64             `json:"download_size"`
	DownloadTime  time.Duration       `json:"download_time"`
	DownloadSpeed float64             `json:"download_speed"`
	DownloadError string              `json:"download_error"`
	UploadSize    float64             `json:"upload_size"`
	UploadTime    time.Duration       `json:"upload_time"`
	UploadSpeed   float64             `json:"upload_speed"`
	UploadError   string              `json:"upload_error"`
	Unlock        *unlock.CheckResult `json:"unlock,omitempty"`
}

func (r *Result) FormatLatencyError() string {
	if r.LatencyError == "" {
		return "N/A"
	}
	return r.LatencyError
}

func (r *Result) FormatUnlock() string {
	return r.Unlock.Summary()
}

func (r *Result) FormatDownloadSpeed() string {
	if r.DownloadError != "" {
		return r.DownloadError
	}
	return formatSpeed(r.DownloadSpeed)
}

func (r *Result) FormatDownloadSpeedValue() string {
	return formatSpeed(r.DownloadSpeed)
}

func (r *Result) FormatLatency() string {
	if r.Latency == 0 {
		return "N/A"
	}
	return fmt.Sprintf("%dms", r.Latency.Milliseconds())
}

func (r *Result) FormatJitter() string {
	if r.Jitter == 0 {
		return "N/A"
	}
	return fmt.Sprintf("%dms", r.Jitter.Milliseconds())
}

func (r *Result) FormatPacketLoss() string {
	return fmt.Sprintf("%.1f%%", r.PacketLoss)
}

func (r *Result) FormatUploadSpeed() string {
	if r.UploadError != "" {
		return r.UploadError
	}
	return formatSpeed(r.UploadSpeed)
}

func (r *Result) FormatUploadSpeedValue() string {
	return formatSpeed(r.UploadSpeed)
}

func (r *Result) FormatDownloadError() string {
	if r.DownloadError == "" {
		return "N/A"
	}
	return r.DownloadError
}

func (r *Result) FormatUploadError() string {
	if r.UploadError == "" {
		return "N/A"
	}
	return r.UploadError
}

func formatSpeed(bytesPerSecond float64) string {
	if bytesPerSecond == 0 {
		return "N/A"
	}
	units := []string{"B/s", "KB/s", "MB/s", "GB/s", "TB/s"}
	unit := 0
	speed := bytesPerSecond
	for speed >= 1024 && unit < len(units)-1 {
		speed /= 1024
		unit++
	}
	return fmt.Sprintf("%.2f%s", speed, units[unit])
}

func (st *SpeedTester) testProxy(name string, proxy *CProxy) *Result {
	return st.testProxyCtx(context.Background(), name, proxy, nil)
}

func (st *SpeedTester) testProxyCtx(ctx context.Context, name string, proxy *CProxy, gate *dialGate) *Result {
	result := &Result{
		ProxyName:   name,
		ProxyType:   proxy.Type().String(),
		ProxyConfig: proxy.Config,
	}

	// 1. 首先进行延迟测试
	latencyResult := st.testLatency(ctx, proxy, st.config.MaxLatency, gate)
	result.Latency = latencyResult.avgLatency
	result.LatencyError = latencyResult.lastError
	result.Jitter = latencyResult.jitter
	result.PacketLoss = latencyResult.packetLoss

	if result.PacketLoss == 100 || ctx.Err() != nil {
		return result
	}
	if st.config.OutputPath != "" && st.config.MaxPacketLoss < 100 && latencyResult.packetLoss > st.config.MaxPacketLoss {
		return result
	}
	if st.config.OutputPath != "" && st.config.MaxLatency > 0 && latencyResult.avgLatency > st.config.MaxLatency {
		return result
	}

	// 2. 非 fast 模式下并发进行下载测试，按需进行上传测试
	if !st.mode.IsFast() {
		var wg sync.WaitGroup

		downloadSummary := newTransferSummary()
		var uploadSummary *transferSummary
		if st.mode.UploadEnabled() {
			uploadSummary = newTransferSummary()
		}

		downloadChunkSize := st.config.DownloadSize / st.config.Concurrent
		if downloadChunkSize > 0 {
			downloadResults := make(chan *downloadResult, st.config.Concurrent)

			for range st.config.Concurrent {
				wg.Add(1)
				go func() {
					defer wg.Done()
					downloadResults <- st.testDownload(ctx, proxy, downloadChunkSize, st.config.Timeout, gate)
				}()
			}
			wg.Wait()

			for range st.config.Concurrent {
				if dr := <-downloadResults; dr != nil {
					downloadSummary.add(dr)
				}
			}
			close(downloadResults)

			result.DownloadSize, result.DownloadTime, result.DownloadSpeed, result.DownloadError = applyTransferSummary(downloadSummary)

			if ctx.Err() != nil {
				return result
			}
			if st.config.OutputPath != "" && st.config.MinDownloadSpeed > 0 && result.DownloadSpeed < st.config.MinDownloadSpeed {
				return result
			}
		}

		if st.mode.UploadEnabled() {
			uploadChunkSize := st.config.UploadSize / st.config.Concurrent
			if uploadChunkSize > 0 {
				uploadResults := make(chan *downloadResult, st.config.Concurrent)

				for range st.config.Concurrent {
					wg.Add(1)
					go func() {
						defer wg.Done()
						uploadResults <- st.testUpload(ctx, proxy, uploadChunkSize, st.config.Timeout, gate)
					}()
				}
				wg.Wait()

				for range st.config.Concurrent {
					if ur := <-uploadResults; ur != nil {
						uploadSummary.add(ur)
					}
				}
				close(uploadResults)

				result.UploadSize, result.UploadTime, result.UploadSpeed, result.UploadError = applyTransferSummary(uploadSummary)
			}
		}
	}

	// 3. 仅对通过基础筛选的存活节点执行流媒体解锁检测
	if len(st.config.UnlockPlatforms) > 0 && ctx.Err() == nil {
		unlockTimeout := st.config.UnlockTimeout
		if unlockTimeout <= 0 {
			unlockTimeout = defaultUnlockTimeout
		}
		unlockCtx, cancel := context.WithTimeout(ctx, unlockTimeout)
		defer cancel()
		client := st.createClient(proxy, unlockTimeout, gate)
		defer client.CloseIdleConnections()
		result.Unlock = unlock.Check(unlockCtx, client, st.config.UnlockPlatforms)
	}

	return result
}

type latencyResult struct {
	avgLatency time.Duration
	jitter     time.Duration
	packetLoss float64
	lastError  string
}

func resolveLatencyProbeTimeout(maxLatency time.Duration) time.Duration {
	if maxLatency <= 0 || maxLatency > latencyProbeMaxTimeout {
		return latencyProbeMaxTimeout
	}
	return maxLatency
}

func (st *SpeedTester) testLatency(ctx context.Context, proxy constant.Proxy, maxLatency time.Duration, gate *dialGate) *latencyResult {
	client := st.createClient(proxy, resolveLatencyProbeTimeout(maxLatency), gate)
	defer client.CloseIdleConnections()

	latencies := make([]time.Duration, 0, latencyProbeCount)
	failedPings := 0
	lastError := ""

	for range latencyProbeCount {
		select {
		case <-ctx.Done():
			res := calculateLatencyStats(latencies, failedPings)
			res.lastError = lastError
			return res
		case <-time.After(latencyProbeInterval):
		}

		start := time.Now()
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, st.downloadURL, nil)
		if err != nil {
			failedPings++
			lastError = err.Error()
		} else {
			resp, err := client.Do(req)
			if err != nil {
				failedPings++
				lastError = err.Error()
			} else {
				resp.Body.Close()
				latencies = append(latencies, time.Since(start))
			}
		}

		if len(latencies) == 0 && failedPings >= latencyEarlyStopFailures {
			break
		}
	}

	res := calculateLatencyStats(latencies, failedPings)
	if len(latencies) == 0 {
		res.lastError = lastError
	}
	return res
}

type downloadResult struct {
	error    string
	bytes    int64
	duration time.Duration
}

type transferSummary struct {
	totalBytes    int64
	totalDuration time.Duration
	successCount  int
	errors        []string
	errorSeen     map[string]struct{}
}

func applyTransferSummary(summary *transferSummary) (float64, time.Duration, float64, string) {
	if summary == nil {
		return 0, 0, 0, ""
	}
	var size float64
	var duration time.Duration
	var speed float64
	var errorMessage string
	if summary.successCount > 0 {
		size = float64(summary.totalBytes)
		duration = summary.averageDuration()
		if duration > 0 {
			speed = float64(summary.totalBytes) / duration.Seconds()
		}
	}
	if len(summary.errors) > 0 {
		errorMessage = strings.Join(summary.errors, "; ")
		// If any transfer error is reported, treat the speed as zero.
		speed = 0
	}
	return size, duration, speed, errorMessage
}

func newTransferSummary() *transferSummary {
	return &transferSummary{
		errorSeen: make(map[string]struct{}),
	}
}

func (s *transferSummary) add(result *downloadResult) {
	if result == nil {
		return
	}
	if result.error != "" {
		s.appendError(result.error)
		return
	}
	s.totalBytes += result.bytes
	s.totalDuration += result.duration
	s.successCount++
}

func (s *transferSummary) appendError(message string) {
	if message == "" {
		return
	}
	if s.errorSeen == nil {
		s.errorSeen = make(map[string]struct{})
	}
	key := errorDedupKey(message)
	if _, exists := s.errorSeen[key]; exists {
		return
	}
	s.errorSeen[key] = struct{}{}
	s.errors = append(s.errors, message)
}

func errorDedupKey(message string) string {
	if idx := strings.LastIndex(message, ", spent "); idx >= 0 {
		return message[:idx]
	}
	return message
}

func (s *transferSummary) averageDuration() time.Duration {
	if s.successCount == 0 {
		return 0
	}
	return s.totalDuration / time.Duration(s.successCount)
}

func (st *SpeedTester) testDownload(ctx context.Context, proxy constant.Proxy, size int, timeout time.Duration, gate *dialGate) *downloadResult {
	client := st.createClient(proxy, timeout, gate)
	defer client.CloseIdleConnections()

	start := time.Now()
	var downloadURL string
	if st.serverMode == serverModeDirectDownload {
		downloadURL = st.downloadURL
	} else {
		downloadURL = fmt.Sprintf("%s/__down?bytes=%d", st.serverBaseURL, size)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return &downloadResult{
			error: fmt.Sprintf("create download request for %s failed: %v", downloadURL, err),
		}
	}
	if st.serverMode == serverModeDirectDownload && size > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", size-1))
	}
	resp, err := client.Do(req)
	if err != nil {
		return &downloadResult{
			error: fmt.Sprintf("download request to %s failed: %v, spent %s", downloadURL, err, time.Since(start)),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return &downloadResult{
			error: fmt.Sprintf("download response from %s returned %s, spent %s", downloadURL, resp.Status, time.Since(start)),
		}
	}

	downloadBytes, _ := io.Copy(io.Discard, resp.Body)
	return &downloadResult{
		bytes:    downloadBytes,
		duration: time.Since(start),
	}
}

func (st *SpeedTester) testUpload(ctx context.Context, proxy constant.Proxy, size int, timeout time.Duration, gate *dialGate) *downloadResult {
	client := st.createClient(proxy, timeout, gate)
	defer client.CloseIdleConnections()

	reader := NewZeroReader(size)
	uploadURL := fmt.Sprintf("%s/__up", st.serverBaseURL)

	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, reader)
	if err != nil {
		return &downloadResult{
			error: fmt.Sprintf("create upload request for %s failed: %v", uploadURL, err),
		}
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		return &downloadResult{
			error: fmt.Sprintf("upload request to %s failed: %v, spent %s", uploadURL, err, time.Since(start)),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return &downloadResult{
			error: fmt.Sprintf("upload response from %s returned %s, spent %s", uploadURL, resp.Status, time.Since(start)),
		}
	}

	return &downloadResult{
		bytes:    reader.WrittenBytes(),
		duration: time.Since(start),
	}
}

func (st *SpeedTester) createClient(proxy constant.Proxy, timeout time.Duration, gate *dialGate) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if !gate.enter() {
					return nil, context.Canceled
				}
				defer gate.leave()
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				var u16Port uint16
				if port, err := strconv.ParseUint(port, 10, 16); err == nil {
					u16Port = uint16(port)
				}
				return proxy.DialContext(ctx, &constant.Metadata{
					Host:    host,
					DstPort: u16Port,
				})
			},
		},
	}
}

func calculateLatencyStats(latencies []time.Duration, failedPings int) *latencyResult {
	result := &latencyResult{}
	if len(latencies) == 0 {
		if failedPings > 0 {
			result.packetLoss = 100
		}
		return result
	}
	result.packetLoss = float64(failedPings) / float64(latencyProbeCount) * 100

	// 计算平均延迟
	var total time.Duration
	for _, l := range latencies {
		total += l
	}
	result.avgLatency = total / time.Duration(len(latencies))

	// 计算抖动
	var variance float64
	for _, l := range latencies {
		diff := float64(l - result.avgLatency)
		variance += diff * diff
	}
	variance /= float64(len(latencies))
	result.jitter = time.Duration(math.Sqrt(variance))

	return result
}

func convertMappedIPv6ToIPv4(server string) string {
	ip := net.ParseIP(server)
	if ip == nil {
		return server
	}
	if ipv4 := ip.To4(); ipv4 != nil {
		return ipv4.String()
	}
	return server
}
