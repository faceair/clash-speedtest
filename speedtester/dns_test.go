package speedtester

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/metacubex/mihomo/component/resolver"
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

	st := &SpeedTester{config: &Config{ConfigPaths: configPath, FilterRegex: ".*"}}
	proxies, err := st.LoadProxies()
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
