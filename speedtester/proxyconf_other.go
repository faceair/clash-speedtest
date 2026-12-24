//go:build !windows

package speedtester

import "net/url"

// systemProxyFor always returns nil: only Windows keeps its proxy settings in
// a place this tool can read, other platforms rely on the environment
// variables handled by configProxyResolver.
func systemProxyFor(scheme string) (*url.URL, error) {
	return nil, nil
}
