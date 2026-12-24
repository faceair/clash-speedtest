package unlock

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
)

type Status string

const (
	StatusUnlocked      Status = "unlocked"
	StatusOriginalsOnly Status = "originals"
	StatusBlocked       Status = "blocked"
	StatusError         Status = "error"
)

type Platform string

const (
	PlatformNetflix Platform = "netflix"
	PlatformYouTube Platform = "youtube"
	PlatformDisney  Platform = "disney"
	PlatformOpenAI  Platform = "openai"
	PlatformClaude  Platform = "claude"
	PlatformTikTok  Platform = "tiktok"
)

const (
	defaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	maxBodyBytes     = 2 * 1024 * 1024
)

type platformSpec struct {
	id    Platform
	short string
	label string
	probe func(ctx context.Context, client *http.Client) Result
}

var allPlatforms = []platformSpec{
	{id: PlatformNetflix, short: "NF", label: "Netflix", probe: probeNetflix},
	{id: PlatformYouTube, short: "YT", label: "YouTube", probe: probeYouTube},
	{id: PlatformDisney, short: "D+", label: "Disney+", probe: probeDisney},
	{id: PlatformOpenAI, short: "AI", label: "OpenAI", probe: probeOpenAI},
	{id: PlatformClaude, short: "CL", label: "Claude", probe: probeClaude},
	{id: PlatformTikTok, short: "TT", label: "TikTok", probe: probeTikTok},
}

func lookupPlatform(id Platform) (platformSpec, bool) {
	for _, spec := range allPlatforms {
		if spec.id == id {
			return spec, true
		}
	}
	return platformSpec{}, false
}

// SupportedNames returns the canonical platform names in display order.
func SupportedNames() []string {
	names := make([]string, len(allPlatforms))
	for i, spec := range allPlatforms {
		names[i] = string(spec.id)
	}
	return names
}

// ParsePlatforms parses a comma-separated platform list. "all" expands to every
// supported platform. Duplicates are removed while preserving order.
func ParsePlatforms(raw string) ([]Platform, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	var result []Platform
	seen := make(map[Platform]struct{})
	add := func(p Platform) {
		if _, exists := seen[p]; exists {
			return
		}
		seen[p] = struct{}{}
		result = append(result, p)
	}

	for part := range strings.SplitSeq(trimmed, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" {
			continue
		}
		if name == "all" {
			for _, spec := range allPlatforms {
				add(spec.id)
			}
			continue
		}
		spec, ok := lookupPlatform(Platform(name))
		if !ok {
			return nil, fmt.Errorf("unsupported unlock platform %q (supported: %s, all)", name, strings.Join(SupportedNames(), ", "))
		}
		add(spec.id)
	}
	return result, nil
}

type Result struct {
	Platform Platform `json:"platform"`
	Status   Status   `json:"status"`
	Region   string   `json:"region,omitempty"`
	Reason   string   `json:"reason,omitempty"`
}

func (r Result) IsUnlocked() bool {
	return r.Status == StatusUnlocked
}

func (r Result) FormatCompact() string {
	short := strings.ToUpper(string(r.Platform))
	if spec, ok := lookupPlatform(r.Platform); ok {
		short = spec.short
	}
	switch r.Status {
	case StatusUnlocked:
		if r.Region != "" {
			return short + ":" + r.Region
		}
		return short + ":✓"
	case StatusOriginalsOnly:
		if r.Region != "" {
			return short + ":" + r.Region + "*"
		}
		return short + ":*"
	case StatusBlocked:
		return short + ":✗"
	default:
		return short + ":?"
	}
}

func (r Result) FormatDetail() string {
	label := string(r.Platform)
	if spec, ok := lookupPlatform(r.Platform); ok {
		label = spec.label
	}
	status := string(r.Status)
	if r.Region != "" {
		status += " (" + r.Region + ")"
	}
	if r.Reason != "" {
		status += " - " + r.Reason
	}
	return label + ": " + status
}

type CheckResult struct {
	Results []Result `json:"results,omitempty"`
}

func (c *CheckResult) Summary() string {
	if c == nil || len(c.Results) == 0 {
		return "N/A"
	}
	parts := make([]string, len(c.Results))
	for i, r := range c.Results {
		parts[i] = r.FormatCompact()
	}
	return strings.Join(parts, " ")
}

func (c *CheckResult) UnlocksAll(required []Platform) bool {
	if len(required) == 0 {
		return true
	}
	if c == nil {
		return false
	}
	for _, req := range required {
		found := false
		for _, r := range c.Results {
			if r.Platform == req && r.IsUnlocked() {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Check probes every requested platform concurrently using client and preserves
// the requested platform order in the returned CheckResult.
func Check(ctx context.Context, client *http.Client, platforms []Platform) *CheckResult {
	if len(platforms) == 0 {
		return nil
	}
	results := make([]Result, len(platforms))
	var wg sync.WaitGroup
	for i, platform := range platforms {
		spec, ok := lookupPlatform(platform)
		if !ok {
			results[i] = Result{Platform: platform, Status: StatusError, Reason: "unsupported platform"}
			continue
		}
		wg.Add(1)
		go func(idx int, s platformSpec) {
			defer wg.Done()
			res := s.probe(ctx, client)
			res.Platform = s.id
			res.Region = strings.ToUpper(strings.TrimSpace(res.Region))
			results[idx] = res
		}(i, spec)
	}
	wg.Wait()
	return &CheckResult{Results: results}
}

func noRedirectClient(base *http.Client) *http.Client {
	clone := *base
	clone.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &clone
}

func doGet(ctx context.Context, client *http.Client, targetURL string, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return client.Do(req)
}

func readBodyLimited(body io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxBodyBytes))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func drainClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 32*1024))
	_ = body.Close()
}

func parseCFTraceLoc(body string) string {
	for line := range strings.SplitSeq(body, "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), "loc="); ok {
			return strings.ToUpper(strings.TrimSpace(after))
		}
	}
	return ""
}

func extractGroup(re *regexp.Regexp, text string) string {
	matches := re.FindStringSubmatch(text)
	if len(matches) < 2 {
		return ""
	}
	return matches[1]
}

// MergePlatforms combines check and required platform lists without duplicates.
func MergePlatforms(base, extra []Platform) []Platform {
	merged := slices.Clone(base)
	for _, p := range extra {
		if !slices.Contains(merged, p) {
			merged = append(merged, p)
		}
	}
	return merged
}
