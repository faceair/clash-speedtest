package speedtester

import (
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/metacubex/mihomo/common/orderedmap"
	"github.com/metacubex/mihomo/common/utils"
	"github.com/metacubex/mihomo/component/resolver"
	"github.com/metacubex/mihomo/config"
	mdns "github.com/metacubex/mihomo/dns"
)

// proxyDNS holds the DNS resolver built from a config file's top-level `dns` section.
// It is applied before dialing proxies loaded from that config so that settings such as
// `proxy-server-nameserver-policy` take effect when resolving proxy server hostnames.
type proxyDNS struct {
	resolvers   mdns.Resolvers
	disableIPv6 bool
}

// apply installs the resolver into mihomo's global resolver slots used when dialing
// proxy servers. A nil receiver resets the slots back to the default system resolver.
func (d *proxyDNS) apply() {
	if d == nil {
		resolver.DefaultResolver = nil
		resolver.ProxyServerHostResolver = nil
		resolver.DisableIPv6 = true
		return
	}

	resolver.DefaultResolver = d.resolvers
	if d.resolvers.ProxyResolver.Invalid() {
		resolver.ProxyServerHostResolver = d.resolvers.ProxyResolver
	} else {
		resolver.ProxyServerHostResolver = d.resolvers.Resolver
	}
	resolver.DisableIPv6 = d.disableIPv6
}

// newProxyDNS parses the config's `dns` section with mihomo's own config schema and
// builds a resolver using mihomo's DNS implementation. Parsing nameservers through
// mdns.ParseNameServer and constructing the resolver through mdns.NewResolver keeps
// this code aligned with upgrades of the mihomo kernel.
func newProxyDNS(body []byte) (*proxyDNS, error) {
	rawCfg, err := config.UnmarshalRawConfig(body)
	if err != nil {
		return nil, err
	}

	rawDNS := rawCfg.DNS
	if !rawDNS.Enable {
		return nil, nil
	}
	if len(rawDNS.NameServer) == 0 {
		return nil, errors.New("if DNS configuration is turned on, NameServer cannot be empty")
	}

	defaultNS, err := parseProxyNameServers(rawDNS.DefaultNameserver, false, rawDNS.PreferH3)
	if err != nil {
		return nil, err
	}
	mainNS, err := parseProxyNameServers(rawDNS.NameServer, rawDNS.RespectRules, rawDNS.PreferH3)
	if err != nil {
		return nil, err
	}
	proxyServerNS, err := parseProxyNameServers(rawDNS.ProxyServerNameserver, false, rawDNS.PreferH3)
	if err != nil {
		return nil, err
	}
	proxyServerPolicy, err := parseProxyNameServerPolicy(
		rawDNS.ProxyServerNameserverPolicy,
		"dns.proxy-server-nameserver-policy",
		rawDNS.PreferH3,
	)
	if err != nil {
		return nil, err
	}
	if len(proxyServerPolicy) != 0 && len(proxyServerNS) == 0 {
		return nil, errors.New("disallow empty `proxy-server-nameserver` when `proxy-server-nameserver-policy` is set")
	}
	mainPolicy, err := parseProxyNameServerPolicy(
		rawDNS.NameServerPolicy,
		"dns.nameserver-policy",
		rawDNS.PreferH3,
	)
	if err != nil {
		return nil, err
	}
	if len(mainPolicy) != 0 && rawDNS.RespectRules {
		for i := range mainPolicy {
			for j := range mainPolicy[i].NameServers {
				if mainPolicy[i].NameServers[j].ProxyName == "" {
					mainPolicy[i].NameServers[j].ProxyName = mdns.RespectRules
				}
			}
		}
	}
	directNS, err := parseProxyNameServers(rawDNS.DirectNameServer, false, rawDNS.PreferH3)
	if err != nil {
		return nil, err
	}

	ipv6 := rawDNS.IPv6 && rawCfg.IPv6
	resolvers := mdns.NewResolver(mdns.Config{
		Main:               mainNS,
		Default:            defaultNS,
		ProxyServer:        proxyServerNS,
		ProxyServerPolicy:  proxyServerPolicy,
		DirectServer:       directNS,
		DirectFollowPolicy: rawDNS.DirectNameServerFollowPolicy,
		IPv6:               ipv6,
		IPv6Timeout:        rawDNS.IPv6Timeout,
		Policy:             mainPolicy,
		CacheAlgorithm:     rawDNS.CacheAlgorithm,
		CacheMaxSize:       rawDNS.CacheMaxSize,
	})

	return &proxyDNS{
		resolvers:   resolvers,
		disableIPv6: !rawCfg.IPv6,
	}, nil
}

func parseProxyNameServers(servers []string, respectRules, preferH3 bool) ([]mdns.NameServer, error) {
	if len(servers) == 0 {
		return nil, nil
	}
	if mdns.ParseNameServer == nil {
		return nil, errors.New("mihomo DNS nameserver parser is not initialized")
	}

	nameservers, err := mdns.ParseNameServer(servers)
	if err != nil {
		return nil, err
	}
	for i := range nameservers {
		if preferH3 {
			nameservers[i].PreferH3 = true
		}
		if respectRules && nameservers[i].ProxyName == "" {
			nameservers[i].ProxyName = mdns.RespectRules
		}
	}
	return nameservers, nil
}

func parseProxyNameServerPolicy(policy *orderedmap.OrderedMap[string, any], adapterName string, preferH3 bool) ([]mdns.Policy, error) {
	if policy == nil || policy.Len() == 0 {
		return nil, nil
	}

	policies := make([]mdns.Policy, 0, policy.Len())
	for pair := policy.Oldest(); pair != nil; pair = pair.Next() {
		domains, err := parsePolicyDomains(pair.Key, adapterName)
		if err != nil {
			return nil, err
		}
		servers, err := utils.ToStringSlice(pair.Value)
		if err != nil {
			return nil, fmt.Errorf("%s[%s]: %w", adapterName, pair.Key, err)
		}
		nameservers, err := parseProxyNameServers(servers, false, preferH3)
		if err != nil {
			return nil, fmt.Errorf("%s[%s]: %w", adapterName, pair.Key, err)
		}
		for _, domain := range domains {
			if domain == "" {
				continue
			}
			policies = append(policies, mdns.Policy{
				Domain:      domain,
				NameServers: nameservers,
			})
		}
	}
	return policies, nil
}

// parsePolicyDomains mirrors mihomo's domain-policy key parsing. Matchers that require
// geodata or rule providers (geosite:/rule-set:) are skipped because this tool only
// resolves proxy server hostnames and does not load geodata or rule providers.
func parsePolicyDomains(key, adapterName string) ([]string, error) {
	if strings.Contains(key, ",") {
		parts := strings.Split(key, ",")
		domains := make([]string, 0, len(parts))
		for _, part := range parts {
			if isUnsupportedPolicyMatcher(part) {
				log.Printf("skip unsupported %s domain matcher %q: geodata/rule providers are not loaded", adapterName, part)
				continue
			}
			domains = append(domains, part)
		}
		return domains, nil
	}
	if isUnsupportedPolicyMatcher(key) {
		log.Printf("skip unsupported %s domain matcher %q: geodata/rule providers are not loaded", adapterName, key)
		return nil, nil
	}
	return []string{key}, nil
}

func isUnsupportedPolicyMatcher(domain string) bool {
	lower := strings.ToLower(strings.TrimSpace(domain))
	return strings.HasPrefix(lower, "geosite:") || strings.HasPrefix(lower, "rule-set:")
}
