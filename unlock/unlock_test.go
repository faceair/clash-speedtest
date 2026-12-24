package unlock

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestParsePlatforms(t *testing.T) {
	got, err := ParsePlatforms("netflix, OpenAI, netflix, disney")
	if err != nil {
		t.Fatalf("ParsePlatforms failed: %v", err)
	}
	want := []Platform{PlatformNetflix, PlatformOpenAI, PlatformDisney}
	if !slices.Equal(got, want) {
		t.Fatalf("expected %v, got %v", want, got)
	}

	all, err := ParsePlatforms("all")
	if err != nil {
		t.Fatalf("ParsePlatforms(all) failed: %v", err)
	}
	if len(all) != len(allPlatforms) {
		t.Fatalf("expected %d platforms, got %d", len(allPlatforms), len(all))
	}

	if _, err := ParsePlatforms("netflix,unknown"); err == nil {
		t.Fatal("expected error for unknown platform")
	}
}

func TestCheckResultSummaryAndUnlocksAll(t *testing.T) {
	res := &CheckResult{
		Results: []Result{
			{Platform: PlatformNetflix, Status: StatusUnlocked, Region: "JP"},
			{Platform: PlatformYouTube, Status: StatusOriginalsOnly, Region: "US"},
			{Platform: PlatformDisney, Status: StatusBlocked},
			{Platform: PlatformOpenAI, Status: StatusError, Reason: "timeout"},
		},
	}
	if got, want := res.Summary(), "NF:JP YT:US* D+:✗ AI:?"; got != want {
		t.Fatalf("expected summary %q, got %q", want, got)
	}
	if !res.UnlocksAll([]Platform{PlatformNetflix}) {
		t.Fatal("expected netflix to satisfy requirement")
	}
	if res.UnlocksAll([]Platform{PlatformYouTube}) {
		t.Fatal("expected originals-only status not to satisfy full unlock requirement")
	}
	if res.UnlocksAll([]Platform{PlatformNetflix, PlatformDisney}) {
		t.Fatal("expected blocked disney to fail requirement")
	}
}

func TestProbesWithMockServers(t *testing.T) {
	origNFNonOrig, origNFOrig := netflixNonOriginalURL, netflixOriginalURL
	origYT, origDisney := youtubePremiumURL, disneyHomeURL
	origOAITrace, origOAIHome := openaiTraceURL, openaiHomeURL
	origCLTrace, origCLHome := claudeTraceURL, claudeHomeURL
	origTT := tiktokHomeURL
	t.Cleanup(func() {
		netflixNonOriginalURL, netflixOriginalURL = origNFNonOrig, origNFOrig
		youtubePremiumURL, disneyHomeURL = origYT, origDisney
		openaiTraceURL, openaiHomeURL = origOAITrace, origOAIHome
		claudeTraceURL, claudeHomeURL = origCLTrace, origCLHome
		tiktokHomeURL = origTT
	})

	nfMode := "full"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nf-nonorig":
			if nfMode == "full" {
				w.Header().Set("Location", "https://www.netflix.com/en-jp/title/81280792")
				w.WriteHeader(http.StatusMovedPermanently)
				return
			}
			if nfMode == "login" {
				w.Header().Set("Location", "https://www.netflix.com/login")
				w.WriteHeader(http.StatusFound)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case "/nf-orig":
			w.Header().Set("Location", "https://www.netflix.com/sg/title/80018499")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/yt":
			_, _ = w.Write([]byte(`{"countryCode":"jp","premiumPurchaseButton":true}`))
		case "/disney":
			w.Header().Set("Location", "https://disneyplus.disney.co.jp/")
			w.WriteHeader(http.StatusFound)
		case "/oai-trace":
			_, _ = w.Write([]byte("fl=1\nloc=US\n"))
		case "/oai-home":
			_, _ = w.Write([]byte("ok"))
		case "/cl-trace":
			_, _ = w.Write([]byte("fl=1\nloc=HK\n"))
		case "/cl-home":
			w.WriteHeader(http.StatusOK)
		case "/tt":
			_, _ = w.Write([]byte(`{"region":"JP"}`))
		case "/err-home":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/cf-home":
			w.Header().Set("Cf-Mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
		case "/disney-header":
			w.Header().Set("region", "us")
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	netflixNonOriginalURL = srv.URL + "/nf-nonorig"
	netflixOriginalURL = srv.URL + "/nf-orig"
	youtubePremiumURL = srv.URL + "/yt"
	disneyHomeURL = srv.URL + "/disney"
	openaiTraceURL = srv.URL + "/oai-trace"
	openaiHomeURL = srv.URL + "/oai-home"
	claudeTraceURL = srv.URL + "/cl-trace"
	claudeHomeURL = srv.URL + "/cl-home"
	tiktokHomeURL = srv.URL + "/tt"

	got := Check(context.Background(), srv.Client(), []Platform{
		PlatformNetflix, PlatformYouTube, PlatformDisney, PlatformOpenAI, PlatformClaude, PlatformTikTok,
	})
	if want := "NF:JP YT:JP D+:JP AI:US CL:✗ TT:JP"; got.Summary() != want {
		t.Fatalf("expected %q, got %q", want, got.Summary())
	}

	nfMode = "originals"
	nfOnly := Check(context.Background(), srv.Client(), []Platform{PlatformNetflix})
	if nfOnly.Results[0].Status != StatusOriginalsOnly || nfOnly.Results[0].Region != "SG" {
		t.Fatalf("expected originals-only SG, got %+v", nfOnly.Results[0])
	}
	if !strings.Contains(nfOnly.Results[0].FormatDetail(), "Netflix: originals (SG)") {
		t.Fatalf("unexpected detail format: %q", nfOnly.Results[0].FormatDetail())
	}

	nfMode = "login"
	nfLogin := Check(context.Background(), srv.Client(), []Platform{PlatformNetflix})
	if nfLogin.Results[0].Status != StatusBlocked {
		t.Fatalf("expected login redirect to be blocked, got %+v", nfLogin.Results[0])
	}

	openaiHomeURL = srv.URL + "/err-home"
	oaiErr := Check(context.Background(), srv.Client(), []Platform{PlatformOpenAI})
	if oaiErr.Results[0].Status != StatusError {
		t.Fatalf("expected 503 homepage to return error, got %+v", oaiErr.Results[0])
	}

	claudeTraceURL = srv.URL + "/oai-trace"
	claudeHomeURL = srv.URL + "/cf-home"
	clCF := Check(context.Background(), srv.Client(), []Platform{PlatformClaude})
	if clCF.Results[0].Status != StatusError || clCF.Results[0].Reason != "cloudflare challenge" {
		t.Fatalf("expected cloudflare challenge to return error instead of blocked, got %+v", clCF.Results[0])
	}

	disneyHomeURL = srv.URL + "/disney-header"
	disneyHeader := Check(context.Background(), srv.Client(), []Platform{PlatformDisney})
	if disneyHeader.Results[0].Status != StatusUnlocked || disneyHeader.Results[0].Region != "US" {
		t.Fatalf("expected disney region header to yield US, got %+v", disneyHeader.Results[0])
	}
}
