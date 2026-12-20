package speedtester

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/metacubex/mihomo/component/resolver"
	"github.com/metacubex/mihomo/config"
	mdns "github.com/metacubex/mihomo/dns"
	mdnsmsg "github.com/miekg/dns"
)

func startTestDNSServer(t *testing.T, name, ip string) string {
	t.Helper()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp failed: %v", err)
	}
	handler := mdnsmsg.HandlerFunc(func(w mdnsmsg.ResponseWriter, r *mdnsmsg.Msg) {
		msg := new(mdnsmsg.Msg)
		msg.SetReply(r)
		for _, q := range r.Question {
			if q.Qtype == mdnsmsg.TypeA && q.Name == mdnsmsg.Fqdn(name) {
				msg.Answer = append(msg.Answer, &mdnsmsg.A{
					Hdr: mdnsmsg.RR_Header{
						Name:   q.Name,
						Rrtype: mdnsmsg.TypeA,
						Class:  mdnsmsg.ClassINET,
						Ttl:    60,
					},
					A: net.ParseIP(ip).To4(),
				})
			}
		}
		_ = w.WriteMsg(msg)
	})
	server := &mdnsmsg.Server{PacketConn: pc, Handler: handler}
	go func() {
		_ = server.ActivateAndServe()
	}()
	t.Cleanup(func() {
		_ = server.Shutdown()
	})
	return pc.LocalAddr().String()
}

func TestProxyDNSAppliesProxyServerNameserverPolicy(t *testing.T) {
	dnsAddr := startTestDNSServer(t, "probe.test", "10.2.3.4")
	cfg := fmt.Sprintf(`dns:
  enable: true
  nameserver: [system]
  default-nameserver: [223.5.5.5]
  proxy-server-nameserver: ['rcode://name_error']
  proxy-server-nameserver-policy:
    'probe.test': ['udp://%s']
`, dnsAddr)

	pd, err := newProxyDNS([]byte(cfg))
	if err != nil {
		t.Fatalf("newProxyDNS failed: %v", err)
	}
	if pd == nil {
		t.Fatal("expected proxy DNS to be created")
	}
	t.Cleanup((*proxyDNS)(nil).apply)
	pd.apply()
	if resolver.ProxyServerHostResolver == nil {
		t.Fatal("expected ProxyServerHostResolver to be configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ips, err := resolver.LookupIPWithResolver(ctx, "probe.test", resolver.ProxyServerHostResolver)
	if err != nil {
		t.Fatalf("lookup probe.test failed: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "10.2.3.4" {
		t.Fatalf("expected probe.test to resolve to 10.2.3.4, got %v", ips)
	}

	if _, err := resolver.LookupIPWithResolver(ctx, "unmatched.test", resolver.ProxyServerHostResolver); err == nil {
		t.Fatal("expected unmatched.test to fail via proxy-server-nameserver")
	}
}

func TestProxyDNSAppliesDirectNameserverAndHosts(t *testing.T) {
	dnsAddr := startTestDNSServer(t, "direct.test", "10.7.8.9")
	cfg := fmt.Sprintf(`hosts:
  'host.test': 10.9.9.9
dns:
  enable: true
  nameserver: [system]
  default-nameserver: [223.5.5.5]
  direct-nameserver: ['udp://%s']
`, dnsAddr)

	pd, err := newProxyDNS([]byte(cfg))
	if err != nil {
		t.Fatalf("newProxyDNS failed: %v", err)
	}
	if pd == nil {
		t.Fatal("expected proxy DNS to be created")
	}
	t.Cleanup((*proxyDNS)(nil).apply)
	pd.apply()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ips, err := resolver.LookupIPWithResolver(ctx, "host.test", resolver.ProxyServerHostResolver)
	if err != nil {
		t.Fatalf("lookup host.test failed: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "10.9.9.9" {
		t.Fatalf("expected host.test to resolve to 10.9.9.9, got %v", ips)
	}

	ips, err = resolver.LookupIPWithResolver(ctx, "direct.test", resolver.DirectHostResolver)
	if err != nil {
		t.Fatalf("lookup direct.test failed: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "10.7.8.9" {
		t.Fatalf("expected direct.test to resolve to 10.7.8.9, got %v", ips)
	}
}

func TestProxyDNSSanitizesGeoMatchers(t *testing.T) {
	dnsAddr := startTestDNSServer(t, "probe.test", "10.2.3.4")
	cfg := fmt.Sprintf(`dns:
  enable: true
  nameserver: ['rcode://name_error']
  fallback: ['rcode://refused']
  fallback-filter:
    geoip: true
    geosite: [cn]
  default-nameserver: [223.5.5.5]
  nameserver-policy:
    'geosite:cn': ['udp://%s']
    'geosite:cn,probe.test': ['udp://%s']
`, dnsAddr, dnsAddr)

	pd, err := newProxyDNS([]byte(cfg))
	if err != nil {
		t.Fatalf("newProxyDNS failed: %v", err)
	}
	if pd == nil {
		t.Fatal("expected proxy DNS to be created")
	}
	t.Cleanup((*proxyDNS)(nil).apply)
	pd.apply()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ips, err := resolver.LookupIPWithResolver(ctx, "probe.test", resolver.DefaultResolver)
	if err != nil {
		t.Fatalf("lookup probe.test failed: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "10.2.3.4" {
		t.Fatalf("expected probe.test to resolve to 10.2.3.4, got %v", ips)
	}
}

func TestProxyDNSResetClearsGlobalState(t *testing.T) {
	pd, err := newProxyDNS([]byte(`hosts:
  'host.test': 10.9.9.9
dns:
  enable: true
  nameserver: [system]
  default-nameserver: [223.5.5.5]
`))
	if err != nil {
		t.Fatalf("newProxyDNS failed: %v", err)
	}
	if pd == nil {
		t.Fatal("expected proxy DNS to be created")
	}
	pd.apply()
	t.Cleanup((*proxyDNS)(nil).apply)

	node, ok := resolver.DefaultHosts.Search("host.test", false)
	if !ok || len(node.IPs) != 1 || node.IPs[0].String() != "10.9.9.9" {
		t.Fatalf("expected host.test to resolve via hosts before reset, got %v, ok=%v", node, ok)
	}

	(*proxyDNS)(nil).apply()
	if resolver.DefaultResolver != nil || resolver.ProxyServerHostResolver != nil || resolver.DirectHostResolver != nil {
		t.Fatal("expected resolvers to be reset")
	}
	if _, ok := resolver.DefaultHosts.Search("host.test", false); ok {
		t.Fatal("expected hosts to be cleared after reset")
	}
}

// TestMihomoDNSConfigFieldsCovered fails when a mihomo upgrade adds fields to the
// DNS config structs. That signals this file needs updating to map the new option.
func TestMihomoDNSConfigFieldsCovered(t *testing.T) {
	mappedResolverFields := map[string]string{
		"Main":                 "cfg.DNS.NameServer",
		"Fallback":             "cfg.DNS.Fallback",
		"Default":              "cfg.DNS.DefaultNameserver",
		"ProxyServer":          "cfg.DNS.ProxyServerNameserver",
		"DirectServer":         "cfg.DNS.DirectNameServer",
		"DirectFollowPolicy":   "cfg.DNS.DirectFollowPolicy",
		"IPv6":                 "cfg.DNS.IPv6 && cfg.General.IPv6",
		"IPv6Timeout":          "cfg.DNS.IPv6Timeout",
		"FallbackIPFilter":     "cfg.DNS.FallbackIPFilter",
		"FallbackDomainFilter": "cfg.DNS.FallbackDomainFilter",
		"FallbackLazyQuery":    "cfg.DNS.FallbackLazyQuery",
		"Policy":               "cfg.DNS.NameServerPolicy",
		"ProxyServerPolicy":    "cfg.DNS.ProxyServerPolicy",
		"CacheAlgorithm":       "cfg.DNS.CacheAlgorithm",
		"CacheMaxSize":         "cfg.DNS.CacheMaxSize",
	}
	resolverType := reflect.TypeOf(mdns.Config{})
	for i := 0; i < resolverType.NumField(); i++ {
		field := resolverType.Field(i).Name
		if _, ok := mappedResolverFields[field]; !ok {
			t.Errorf("mihomo dns.Config has new field %q; map it in newProxyDNS in speedtester/dns.go", field)
		}
	}

	knownConfigFields := map[string]string{
		"Enable":                "checked before parsing",
		"PreferH3":              "handled by config.ParseRawConfig into NameServer",
		"IPv6":                  "combined with general ipv6 and passed to mdns.Config.IPv6",
		"IPv6Timeout":           "passed to mdns.Config.IPv6Timeout",
		"UseHosts":              "resolver always applies hosts through resolver.DefaultHosts",
		"UseSystemHosts":        "passed to resolver.UseSystemHosts",
		"NameServer":            "passed to mdns.Config.Main",
		"Fallback":              "passed to mdns.Config.Fallback",
		"FallbackIPFilter":      "passed to mdns.Config.FallbackIPFilter",
		"FallbackDomainFilter":  "passed to mdns.Config.FallbackDomainFilter",
		"FallbackLazyQuery":     "passed to mdns.Config.FallbackLazyQuery",
		"Listen":                "ignored: inbound DNS server is not started",
		"ListenRoutingMark":     "ignored: inbound DNS server is not started",
		"EnhancedMode":          "ignored: forced to normal (no inbound DNS/fake-ip)",
		"DefaultNameserver":     "passed to mdns.Config.Default",
		"CacheAlgorithm":        "passed to mdns.Config.CacheAlgorithm",
		"CacheMaxSize":          "passed to mdns.Config.CacheMaxSize",
		"FakeIPRange":           "ignored: fake-ip is not used",
		"FakeIPPool":            "ignored: fake-ip is not used",
		"FakeIPRange6":          "ignored: fake-ip is not used",
		"FakeIPPool6":           "ignored: fake-ip is not used",
		"FakeIPSkipper":         "ignored: fake-ip is not used",
		"FakeIPTTL":             "ignored: fake-ip is not used",
		"FakeIPDisableMapping":  "ignored: fake-ip is not used",
		"NameServerPolicy":      "passed to mdns.Config.Policy",
		"ProxyServerNameserver": "passed to mdns.Config.ProxyServer",
		"ProxyServerPolicy":     "passed to mdns.Config.ProxyServerPolicy",
		"DirectNameServer":      "passed to mdns.Config.DirectServer",
		"DirectFollowPolicy":    "passed to mdns.Config.DirectFollowPolicy",
	}
	configType := reflect.TypeOf(config.DNS{})
	for i := 0; i < configType.NumField(); i++ {
		field := configType.Field(i).Name
		if _, ok := knownConfigFields[field]; !ok {
			t.Errorf("mihomo config.DNS has new field %q; map it in newProxyDNS or document it in TestMihomoDNSConfigFieldsCovered", field)
		}
	}
}

func TestNewProxyDNSDisabled(t *testing.T) {
	proxyDNS, err := newProxyDNS([]byte("dns:\n  enable: false\n"))
	if err != nil {
		t.Fatalf("newProxyDNS failed: %v", err)
	}
	if proxyDNS != nil {
		t.Fatal("expected nil proxy DNS when dns is disabled")
	}
}

func TestLoadProxiesAttachesProxyDNS(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	configBody := `dns:
  enable: true
  nameserver: ['223.5.5.5']
proxies:
  - { name: test-ss, type: ss, server: 127.0.0.1, port: 8388, cipher: aes-128-gcm, password: pass }
`
	if err := os.WriteFile(configPath, []byte(configBody), 0o644); err != nil {
		t.Fatalf("write config failed: %v", err)
	}

	st := &SpeedTester{
		config:      &Config{ConfigPaths: configPath, FilterRegex: ".*"},
		configProxy: newConfigProxyResolver(),
	}
	proxies, _, err := st.LoadProxies()
	if err != nil {
		t.Fatalf("LoadProxies failed: %v", err)
	}
	proxy, ok := proxies["test-ss"]
	if !ok {
		t.Fatalf("expected test-ss proxy to be loaded, got %v", proxies)
	}
	if proxy.dns == nil {
		t.Fatal("expected proxy to have DNS config attached")
	}
}
