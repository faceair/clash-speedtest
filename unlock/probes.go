package unlock

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

var (
	netflixNonOriginalURL = "https://www.netflix.com/title/81280792"
	netflixOriginalURL    = "https://www.netflix.com/title/80018499"
	youtubePremiumURL     = "https://www.youtube.com/premium"
	disneyHomeURL         = "https://www.disneyplus.com/"
	openaiTraceURL        = "https://chatgpt.com/cdn-cgi/trace"
	openaiHomeURL         = "https://chatgpt.com/"
	claudeTraceURL        = "https://claude.ai/cdn-cgi/trace"
	claudeHomeURL         = "https://claude.ai/"
	tiktokHomeURL         = "https://www.tiktok.com/"

	youtubeCountryRegexp = regexp.MustCompile(`"(?:countryCode|INNERTUBE_CONTEXT_GL)":"([A-Za-z]{2})"`)
	tiktokRegionRegexp   = regexp.MustCompile(`"(?:region|countryCode)":"([A-Za-z]{2})"`)
	localePathRegexp     = regexp.MustCompile(`^/(?:[a-z]{2}-)?([a-z]{2})(?:/|$)`)
)

// Regions where OpenAI and Claude web access are generally unavailable.
var (
	openaiBlockedRegions = []string{"CN", "HK", "MO", "RU", "BY", "IR", "KP", "SY", "CU", "VE"}
	claudeBlockedRegions = []string{"CN", "HK", "MO", "RU", "BY", "IR", "KP", "SY", "CU"}
)

func probeNetflix(ctx context.Context, client *http.Client) Result {
	nrClient := noRedirectClient(client)
	resp, err := doGet(ctx, nrClient, netflixNonOriginalURL, nil)
	if err != nil {
		return Result{Status: StatusError, Reason: err.Error()}
	}
	drainClose(resp.Body)

	switch resp.StatusCode {
	case http.StatusOK:
		region := fetchNetflixRegion(ctx, nrClient)
		return Result{Status: StatusUnlocked, Region: region}
	case http.StatusMovedPermanently, http.StatusFound:
		location := resp.Header.Get("Location")
		if !isNetflixTitleRedirect(location) {
			return classifyUnexpectedNetflixRedirect(location)
		}
		region := regionFromNetflixLocation(location)
		if region == "" {
			region = fetchNetflixRegion(ctx, nrClient)
		}
		return Result{Status: StatusUnlocked, Region: region}
	case http.StatusNotFound:
		origResp, err := doGet(ctx, nrClient, netflixOriginalURL, nil)
		if err != nil {
			return Result{Status: StatusError, Reason: err.Error()}
		}
		drainClose(origResp.Body)
		if origResp.StatusCode == http.StatusOK {
			return Result{Status: StatusOriginalsOnly, Region: "US", Reason: "originals only"}
		}
		if origResp.StatusCode == http.StatusMovedPermanently || origResp.StatusCode == http.StatusFound {
			location := origResp.Header.Get("Location")
			if !isNetflixTitleRedirect(location) {
				return classifyUnexpectedNetflixRedirect(location)
			}
			region := regionFromNetflixLocation(location)
			if region == "" {
				region = "US"
			}
			return Result{Status: StatusOriginalsOnly, Region: region, Reason: "originals only"}
		}
		return Result{Status: StatusBlocked, Reason: fmt.Sprintf("originals HTTP %d", origResp.StatusCode)}
	case http.StatusForbidden:
		return Result{Status: StatusBlocked, Reason: "HTTP 403"}
	default:
		return Result{Status: StatusError, Reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
}

func isNetflixTitleRedirect(location string) bool {
	if location == "" {
		return false
	}
	parsed, err := url.Parse(location)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "" && host != "netflix.com" && !strings.HasSuffix(host, ".netflix.com") {
		return false
	}
	return strings.Contains(strings.ToLower(parsed.Path), "/title/")
}

func classifyUnexpectedNetflixRedirect(location string) Result {
	lower := strings.ToLower(location)
	if strings.Contains(lower, "/login") || strings.Contains(lower, "unsupported") || strings.Contains(lower, "not-available") {
		return Result{Status: StatusBlocked, Reason: "redirected away from title"}
	}
	return Result{Status: StatusError, Reason: "unexpected redirect"}
}

func fetchNetflixRegion(ctx context.Context, nrClient *http.Client) string {
	resp, err := doGet(ctx, nrClient, netflixOriginalURL, nil)
	if err != nil {
		return ""
	}
	drainClose(resp.Body)
	if region := regionFromNetflixLocation(resp.Header.Get("Location")); region != "" {
		return region
	}
	if resp.StatusCode == http.StatusOK {
		return "US"
	}
	return ""
}

func regionFromNetflixLocation(location string) string {
	if location == "" {
		return ""
	}
	parsed, err := url.Parse(location)
	if err != nil {
		return ""
	}
	path := strings.ToLower(parsed.Path)
	parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 2)
	if len(parts) == 0 || parts[0] == "" || parts[0] == "title" {
		return ""
	}
	seg := parts[0]
	if _, region, ok := strings.Cut(seg, "-"); ok && len(region) == 2 {
		return strings.ToUpper(region)
	}
	if len(seg) == 2 {
		return strings.ToUpper(seg)
	}
	return ""
}

func probeYouTube(ctx context.Context, client *http.Client) Result {
	resp, err := doGet(ctx, client, youtubePremiumURL, map[string]string{
		"Cookie": "CONSENT=YES+cb.20210328-17-p0.en+FX+417",
	})
	if err != nil {
		return Result{Status: StatusError, Reason: err.Error()}
	}
	defer resp.Body.Close()

	body, err := readBodyLimited(resp.Body)
	if err != nil {
		return Result{Status: StatusError, Reason: err.Error()}
	}
	if strings.Contains(body, "www.google.cn") {
		return Result{Status: StatusBlocked, Region: "CN", Reason: "redirected to google.cn"}
	}
	if strings.Contains(body, "Premium is not available in your country") {
		return Result{Status: StatusBlocked, Reason: "not available in region"}
	}
	if resp.StatusCode >= 400 {
		return Result{Status: StatusError, Reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	if strings.Contains(body, "premiumPurchaseButton") || strings.Contains(body, "manageSubscriptionButton") || strings.Contains(body, "/month") || strings.Contains(body, "/月") {
		region := strings.ToUpper(extractGroup(youtubeCountryRegexp, body))
		return Result{Status: StatusUnlocked, Region: region}
	}
	return Result{Status: StatusBlocked, Reason: "no premium marker"}
}

func probeDisney(ctx context.Context, client *http.Client) Result {
	nrClient := noRedirectClient(client)
	resp, err := doGet(ctx, nrClient, disneyHomeURL, nil)
	if err != nil {
		return Result{Status: StatusError, Reason: err.Error()}
	}
	defer resp.Body.Close()

	if location := resp.Header.Get("Location"); location != "" {
		drainClose(resp.Body)
		lowerLoc := strings.ToLower(location)
		if strings.Contains(lowerLoc, "unavailable") || strings.Contains(lowerLoc, "forbidden") {
			return Result{Status: StatusBlocked, Reason: "region unavailable"}
		}
		if strings.Contains(lowerLoc, "disney.co.jp") {
			return Result{Status: StatusUnlocked, Region: "JP"}
		}
		parsed, parseErr := url.Parse(location)
		if parseErr != nil {
			return Result{Status: StatusError, Reason: "invalid redirect"}
		}
		host := strings.ToLower(parsed.Hostname())
		if host != "" && host != "disneyplus.com" && !strings.HasSuffix(host, ".disneyplus.com") {
			return Result{Status: StatusError, Reason: "unexpected redirect"}
		}
		if region := extractGroup(localePathRegexp, strings.ToLower(parsed.Path)); region != "" {
			return Result{Status: StatusUnlocked, Region: strings.ToUpper(region)}
		}
		return Result{Status: StatusError, Reason: "unrecognized redirect"}
	}

	if resp.StatusCode == http.StatusForbidden {
		drainClose(resp.Body)
		return Result{Status: StatusBlocked, Reason: "HTTP 403"}
	}
	if resp.StatusCode >= 400 {
		drainClose(resp.Body)
		return Result{Status: StatusError, Reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	body, err := readBodyLimited(resp.Body)
	if err != nil {
		return Result{Status: StatusError, Reason: err.Error()}
	}
	lowerBody := strings.ToLower(body)
	if strings.Contains(lowerBody, "forbidden-location") || strings.Contains(lowerBody, "not available in your region") {
		return Result{Status: StatusBlocked, Reason: "region unavailable"}
	}
	for _, c := range resp.Cookies() {
		if strings.EqualFold(c.Name, "x-dss-country") && len(c.Value) == 2 {
			return Result{Status: StatusUnlocked, Region: strings.ToUpper(c.Value)}
		}
	}
	if region := strings.TrimSpace(resp.Header.Get("region")); len(region) == 2 {
		return Result{Status: StatusUnlocked, Region: strings.ToUpper(region)}
	}
	if strings.Contains(lowerBody, "disney+") || strings.Contains(lowerBody, "disneyplus") {
		return Result{Status: StatusUnlocked}
	}
	return Result{Status: StatusError, Reason: "missing disney marker"}
}

func probeOpenAI(ctx context.Context, client *http.Client) Result {
	return probeTraceAndHome(ctx, client, openaiTraceURL, openaiHomeURL, openaiBlockedRegions, func(status int, location, body string) (Result, bool) {
		lower := strings.ToLower(body)
		if strings.Contains(lower, "unsupported_country") || strings.Contains(lower, "unable to load site") || strings.Contains(location, "unsupported") {
			return Result{Status: StatusBlocked, Reason: "unsupported region"}, true
		}
		if status == http.StatusTooManyRequests {
			return Result{Status: StatusBlocked, Reason: "HTTP 429"}, true
		}
		return Result{}, false
	})
}

func probeClaude(ctx context.Context, client *http.Client) Result {
	return probeTraceAndHome(ctx, client, claudeTraceURL, claudeHomeURL, claudeBlockedRegions, func(status int, location, body string) (Result, bool) {
		if strings.Contains(strings.ToLower(location), "app-unavailable-in-region") || strings.Contains(strings.ToLower(body), "app-unavailable-in-region") {
			return Result{Status: StatusBlocked, Reason: "unsupported region"}, true
		}
		return Result{}, false
	})
}

func probeTraceAndHome(
	ctx context.Context,
	client *http.Client,
	traceURL string,
	homeURL string,
	blockedRegions []string,
	classifyHome func(status int, location, body string) (Result, bool),
) Result {
	traceResp, err := doGet(ctx, client, traceURL, nil)
	if err != nil {
		return Result{Status: StatusError, Reason: err.Error()}
	}
	traceBody, err := readBodyLimited(traceResp.Body)
	_ = traceResp.Body.Close()
	if err != nil {
		return Result{Status: StatusError, Reason: err.Error()}
	}
	loc := parseCFTraceLoc(traceBody)
	if loc == "" {
		return Result{Status: StatusError, Reason: "missing trace region"}
	}
	if slices.Contains(blockedRegions, loc) {
		return Result{Status: StatusBlocked, Region: loc, Reason: "unsupported region"}
	}

	nrClient := noRedirectClient(client)
	homeResp, err := doGet(ctx, nrClient, homeURL, nil)
	if err != nil {
		return Result{Status: StatusError, Region: loc, Reason: err.Error()}
	}
	homeBody, err := readBodyLimited(homeResp.Body)
	_ = homeResp.Body.Close()
	if err != nil {
		return Result{Status: StatusError, Region: loc, Reason: err.Error()}
	}
	if res, matched := classifyHome(homeResp.StatusCode, homeResp.Header.Get("Location"), homeBody); matched {
		if res.Region == "" {
			res.Region = loc
		}
		return res
	}
	if strings.EqualFold(homeResp.Header.Get("Cf-Mitigated"), "challenge") {
		return Result{Status: StatusError, Region: loc, Reason: "cloudflare challenge"}
	}
	if homeResp.StatusCode == http.StatusForbidden {
		return Result{Status: StatusBlocked, Region: loc, Reason: "HTTP 403"}
	}
	if homeResp.StatusCode >= http.StatusBadRequest {
		return Result{Status: StatusError, Region: loc, Reason: fmt.Sprintf("HTTP %d", homeResp.StatusCode)}
	}
	return Result{Status: StatusUnlocked, Region: loc}
}

func probeTikTok(ctx context.Context, client *http.Client) Result {
	resp, err := doGet(ctx, client, tiktokHomeURL, nil)
	if err != nil {
		return Result{Status: StatusError, Reason: err.Error()}
	}
	defer resp.Body.Close()

	body, err := readBodyLimited(resp.Body)
	if err != nil {
		return Result{Status: StatusError, Reason: err.Error()}
	}
	if resp.StatusCode == http.StatusForbidden || strings.Contains(body, "Access Denied") || strings.Contains(strings.ToLower(body), "not available in your country") {
		return Result{Status: StatusBlocked, Reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	if region := strings.ToUpper(extractGroup(tiktokRegionRegexp, body)); region != "" {
		if region == "CN" || region == "HK" {
			return Result{Status: StatusBlocked, Region: region, Reason: "unsupported region"}
		}
		return Result{Status: StatusUnlocked, Region: region}
	}
	if resp.StatusCode >= 400 {
		return Result{Status: StatusError, Reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	return Result{Status: StatusBlocked, Reason: "no region marker"}
}
