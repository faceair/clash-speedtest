//go:build windows

package speedtester

import (
	"net/url"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const internetSettingsKey = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`

// systemProxyFor returns the proxy Windows is configured with for scheme, or
// nil when none is enabled. PAC scripts (AutoConfigURL) are not evaluated.
func systemProxyFor(scheme string) (*url.URL, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, internetSettingsKey, registry.QUERY_VALUE)
	if err != nil {
		return nil, nil //nolint:nilerr // unreadable settings are the same as no proxy here
	}
	defer key.Close()

	if enabled, _, err := key.GetIntegerValue("ProxyEnable"); err != nil || enabled == 0 {
		return nil, nil
	}
	server, _, err := key.GetStringValue("ProxyServer")
	if err != nil || strings.TrimSpace(server) == "" {
		return nil, nil
	}
	return parseProxyServer(server, scheme)
}
