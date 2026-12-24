package speedtester

import (
	"log"
	"strings"
	"sync"

	"github.com/metacubex/mihomo/common/orderedmap"
	"github.com/metacubex/mihomo/component/resolver"
	"github.com/metacubex/mihomo/component/trie"
	"github.com/metacubex/mihomo/config"
	C "github.com/metacubex/mihomo/constant"
	mdns "github.com/metacubex/mihomo/dns"
	// config.ParseRawConfig calls a go:linkname target defined in hub/executor.
	_ "github.com/metacubex/mihomo/hub/executor"
)

// proxyDNSMu serializes mutations to mihomo's global DNS resolver slots across
// test batches and single-proxy calls.
var proxyDNSMu sync.Mutex

// proxyDNS holds the DNS resolver built from a config file's top-level `dns` section.
// Parsing is delegated to mihomo's own config.UnmarshalRawConfig / config.ParseRawConfig
// so that new DNS options added by the mihomo kernel are picked up automatically.
type proxyDNS struct {
	resolvers      mdns.Resolvers
	hosts          *trie.DomainTrie[resolver.HostValue]
	disableIPv6    bool
	useSystemHosts bool
}

// apply installs the resolver into mihomo's global resolver slots used when dialing
// proxy servers. A nil receiver resets the slots back to the default system resolver.
func (d *proxyDNS) apply() {
	if d == nil {
		resolver.DefaultResolver = nil
		resolver.ProxyServerHostResolver = nil
		resolver.DirectHostResolver = nil
		resolver.DisableIPv6 = true
		resolver.DefaultHosts = resolver.NewHosts(trie.New[resolver.HostValue]())
		resolver.UseSystemHosts = false
		return
	}

	rs := d.resolvers
	resolver.DefaultResolver = rs.Resolver
	if rs.ProxyResolver.Invalid() {
		resolver.ProxyServerHostResolver = rs.ProxyResolver
	} else {
		resolver.ProxyServerHostResolver = rs.Resolver
	}
	if rs.DirectResolver.Invalid() {
		resolver.DirectHostResolver = rs.DirectResolver
	} else {
		resolver.DirectHostResolver = rs.Resolver
	}
	resolver.DisableIPv6 = d.disableIPv6
	resolver.UseSystemHosts = d.useSystemHosts
	if d.hosts != nil {
		resolver.DefaultHosts = resolver.NewHosts(d.hosts)
	} else {
		resolver.DefaultHosts = resolver.NewHosts(trie.New[resolver.HostValue]())
	}
}

// newProxyDNS parses the config's `dns` section with mihomo's own config schema and
// builds a resolver using mihomo's DNS implementation (nameserver, nameserver-policy,
// proxy-server-nameserver, proxy-server-nameserver-policy, direct-nameserver,
// default-nameserver, fallback/fallback-filter, respect-rules, prefer-h3, ipv6,
// cache, hosts/use-system-hosts, etc.).
func newProxyDNS(body []byte) (*proxyDNS, error) {
	rawCfg, err := config.UnmarshalRawConfig(body)
	if err != nil {
		return nil, err
	}
	if !rawCfg.DNS.Enable {
		return nil, nil
	}

	prepareRawConfigForDNS(rawCfg)

	cfg, err := config.ParseRawConfig(rawCfg)
	if err != nil {
		return nil, err
	}
	if cfg.DNS == nil || !cfg.DNS.Enable {
		return nil, nil
	}

	ipv6 := cfg.DNS.IPv6 && cfg.General.IPv6
	resolvers := mdns.NewResolver(mdns.Config{
		Main:                 cfg.DNS.NameServer,
		Fallback:             cfg.DNS.Fallback,
		Default:              cfg.DNS.DefaultNameserver,
		ProxyServer:          cfg.DNS.ProxyServerNameserver,
		DirectServer:         cfg.DNS.DirectNameServer,
		DirectFollowPolicy:   cfg.DNS.DirectFollowPolicy,
		IPv6:                 ipv6,
		IPv6Timeout:          cfg.DNS.IPv6Timeout,
		FallbackIPFilter:     cfg.DNS.FallbackIPFilter,
		FallbackDomainFilter: cfg.DNS.FallbackDomainFilter,
		FallbackLazyQuery:    cfg.DNS.FallbackLazyQuery,
		Policy:               cfg.DNS.NameServerPolicy,
		ProxyServerPolicy:    cfg.DNS.ProxyServerPolicy,
		CacheAlgorithm:       cfg.DNS.CacheAlgorithm,
		CacheMaxSize:         cfg.DNS.CacheMaxSize,
	})

	return &proxyDNS{
		resolvers:      resolvers,
		hosts:          cfg.Hosts,
		disableIPv6:    !cfg.General.IPv6,
		useSystemHosts: cfg.DNS.UseSystemHosts,
	}, nil
}

// prepareRawConfigForDNS strips everything unrelated to DNS before handing the raw
// config to mihomo's parser. This lets us reuse the kernel's DNS parsing code (which
// evolves with mihomo) without loading proxies, rules, rule providers, geodata,
// listeners or fake-ip state.
func prepareRawConfigForDNS(rawCfg *config.RawConfig) {
	rawCfg.Proxy = nil
	rawCfg.ProxyGroup = nil
	rawCfg.ProxyProvider = nil
	rawCfg.RuleProvider = nil
	rawCfg.Rule = nil
	rawCfg.SubRules = nil
	rawCfg.Listeners = nil
	rawCfg.Tunnels = nil
	rawCfg.Sniffer = config.RawSniffer{}
	rawCfg.ExternalController = ""
	rawCfg.ExternalControllerPipe = ""
	rawCfg.ExternalControllerUnix = ""
	rawCfg.ExternalControllerTLS = ""
	rawCfg.ExternalUI = ""
	rawCfg.ExternalUIName = ""
	rawCfg.Profile.StoreFakeIP = false

	rawCfg.DNS.NameServerPolicy = sanitizeNameServerPolicy(
		rawCfg.DNS.NameServerPolicy,
		"dns.nameserver-policy",
	)
	rawCfg.DNS.ProxyServerNameserverPolicy = sanitizeNameServerPolicy(
		rawCfg.DNS.ProxyServerNameserverPolicy,
		"dns.proxy-server-nameserver-policy",
	)

	if len(rawCfg.DNS.Fallback) != 0 {
		if rawCfg.DNS.FallbackFilter.GeoIP {
			log.Printf("skip unsupported dns.fallback-filter.geoip matcher: geodata is not loaded")
			rawCfg.DNS.FallbackFilter.GeoIP = false
		}
		if len(rawCfg.DNS.FallbackFilter.GeoSite) != 0 {
			log.Printf("skip unsupported dns.fallback-filter.geosite matcher: geodata is not loaded")
			rawCfg.DNS.FallbackFilter.GeoSite = nil
		}
	}

	// Enhanced mode and fake-ip only affect mihomo's inbound DNS server. The speed
	// tester only needs the resolver, so force normal mode to avoid fake-ip pools and
	// rule-set/geosite based fake-ip filters.
	rawCfg.DNS.EnhancedMode = C.DNSNormal
	rawCfg.DNS.FakeIPRange = ""
	rawCfg.DNS.FakeIPRange6 = ""
	rawCfg.DNS.FakeIPFilter = nil
	rawCfg.DNS.FakeIPDisableMapping = false
}

// sanitizeNameServerPolicy drops policy entries that require geodata or rule
// providers (geosite:/rule-set:), because this tool only resolves proxy server
// hostnames and does not load those subsystems.
func sanitizeNameServerPolicy(policy *orderedmap.OrderedMap[string, any], adapterName string) *orderedmap.OrderedMap[string, any] {
	if policy == nil || policy.Len() == 0 {
		return policy
	}

	filtered := orderedmap.New[string, any](policy.Len())
	for pair := policy.Oldest(); pair != nil; pair = pair.Next() {
		key := pair.Key
		if strings.Contains(key, ",") {
			parts := strings.Split(key, ",")
			kept := make([]string, 0, len(parts))
			for _, part := range parts {
				if isUnsupportedPolicyMatcher(part) {
					log.Printf("skip unsupported %s domain matcher %q: geodata/rule providers are not loaded", adapterName, part)
					continue
				}
				if strings.TrimSpace(part) == "" {
					continue
				}
				kept = append(kept, part)
			}
			if len(kept) == 0 {
				continue
			}
			filtered.Set(strings.Join(kept, ","), pair.Value)
			continue
		}
		if isUnsupportedPolicyMatcher(key) {
			log.Printf("skip unsupported %s domain matcher %q: geodata/rule providers are not loaded", adapterName, key)
			continue
		}
		filtered.Set(key, pair.Value)
	}
	return filtered
}

func isUnsupportedPolicyMatcher(domain string) bool {
	lower := strings.ToLower(strings.TrimSpace(domain))
	return strings.HasPrefix(lower, "geosite:") || strings.HasPrefix(lower, "rule-set:")
}
