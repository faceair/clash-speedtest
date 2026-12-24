package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/faceair/clash-speedtest/gist"
	"github.com/faceair/clash-speedtest/ip"
	"github.com/faceair/clash-speedtest/output"
	"github.com/faceair/clash-speedtest/speedtester"
	"github.com/faceair/clash-speedtest/tui"
	"github.com/faceair/clash-speedtest/unlock"
	mihomolog "github.com/metacubex/mihomo/log"
	"gopkg.in/yaml.v2"
)

// Version information injected via ldflags during build
var (
	version = "dev"
	commit  = "unknown"
)

var (
	configPathsConfig = flag.String("c", "", "config file path, also support http(s) url")
	filterRegexConfig = flag.String("f", ".+", "filter proxies by name, use regexp")
	blockKeywords     = flag.String("b", "", "block proxies by keywords, use | to separate multiple keywords (example: -b 'rate|x1|1x')")
	serverURL         = flag.String("server-url", "https://dl.google.com/chrome/mac/universal/stable/GGRO/googlechrome.dmg", "server url or direct download url")
	speedMode         = flag.String("speed-mode", "download", "speed test mode: fast, download, full")
	downloadSize      = flag.Int("download-size", 50*1024*1024, "download size for testing proxies")
	uploadSize        = flag.Int("upload-size", 20*1024*1024, "upload size for testing proxies (full mode only)")
	timeout           = flag.Duration("timeout", time.Second*5, "timeout for testing proxies")
	concurrent        = flag.Int("concurrent", 4, "per-node download/upload concurrent connections")
	parallel          = flag.Int("parallel", 1, "number of proxies tested in parallel (1 tests sequentially)")
	unlockPlatforms   = flag.String("unlock", "", "comma-separated streaming/AI platforms to check (netflix,youtube,disney,openai,claude,tiktok,all)")
	unlockRequire     = flag.String("unlock-require", "", "require these platforms to be fully unlocked for output filtering and early-stop")
	unlockTimeout     = flag.Duration("unlock-timeout", time.Second*5, "timeout for per-node unlock checks")
	outputPath        = flag.String("output", "", "output config file path")
	gistToken         = flag.String("gist-token", "", "github gist token for updating output")
	gistAddress       = flag.String("gist-address", "", "github gist address or id for updating output (filename uses output basename)")
	repoToken         = flag.String("repo-token", "", "github token for updating repository file")
	repoAddress       = flag.String("repo-address", "", "github repository address or owner/repo for updating output")
	repoFilePath      = flag.String("repo-file-path", "", "repository file path for uploading output (default: output basename)")
	repoBranch        = flag.String("repo-branch", "", "repository branch for uploading output (default: repository default branch)")
	maxLatency        = flag.Duration("max-latency", time.Second, "filter latency greater than this value")
	maxPacketLoss     = flag.Float64("max-packet-loss", 100, "filter packet loss greater than this value(unit: %)")
	minDownloadSpeed  = flag.Float64("min-download-speed", 5, "filter download speed less than this value(unit: MB/s)")
	minUploadSpeed    = flag.Float64("min-upload-speed", 2, "filter upload speed less than this value(unit: MB/s, full mode only)")
	earlyStop         = flag.Int("early-stop", 0, "stop testing after this many results pass filters (0 disables)")
	renameNodes       = flag.Bool("rename", true, "rename nodes with IP location and speed")
	renameTemplate    = flag.String("rename-template", "", "name template for renaming (Go text/template). Placeholders: {{.OriginalName}}, {{.Flag}}, {{.CountryCode}}, {{.Index}}, {{.Direction}}, {{.Speed}}, {{.SpeedUnit}}, {{.LatencyMs}}, {{.DownloadSpeedMBps}}, {{.UploadSpeedMBps}}, {{.Unlock}}. Empty = default format")
	fastMode          = flag.Bool("fast", false, "fast mode (alias for --speed-mode fast)")
	versionFlag       = flag.Bool("v", false, "show version information")
	userAgent         = flag.String("ua", "", "User-Agent for fetching config from http(s) URL (default: the mihomo kernel one, clash.meta/<version>)")
)

func main() {
	flag.Parse()
	mihomolog.SetLevel(mihomolog.SILENT)

	// Handle version flag
	if *versionFlag {
		fmt.Printf("clash-speedtest version %s (commit %s), mihomo v%s\n", version, commit, speedtester.MihomoVersion())
		os.Exit(0)
	}

	if *configPathsConfig == "" {
		log.Fatalln("please specify the configuration file")
	}

	var err error
	requestedMode := speedtester.SpeedModeFast
	if !*fastMode {
		requestedMode, err = speedtester.ParseSpeedMode(*speedMode)
		if err != nil {
			log.Fatalf("parse speed mode failed: %s", err)
		}
	}

	parsedUnlock, err := unlock.ParsePlatforms(*unlockPlatforms)
	if err != nil {
		log.Fatalf("parse unlock platforms failed: %s", err)
	}
	parsedUnlockRequire, err := unlock.ParsePlatforms(*unlockRequire)
	if err != nil {
		log.Fatalf("parse unlock-require platforms failed: %s", err)
	}
	checkUnlock := unlock.MergePlatforms(parsedUnlock, parsedUnlockRequire)
	showUnlock := len(checkUnlock) > 0

	speedTester, err := speedtester.New(&speedtester.Config{
		ConfigPaths:      *configPathsConfig,
		FilterRegex:      *filterRegexConfig,
		BlockRegex:       *blockKeywords,
		ServerURL:        *serverURL,
		DownloadSize:     *downloadSize,
		UploadSize:       *uploadSize,
		Timeout:          *timeout,
		Concurrent:       *concurrent,
		Parallel:         *parallel,
		MaxPacketLoss:    *maxPacketLoss,
		MaxLatency:       *maxLatency,
		MinDownloadSpeed: *minDownloadSpeed * 1024 * 1024,
		MinUploadSpeed:   *minUploadSpeed * 1024 * 1024,
		Mode:             requestedMode,
		OutputPath:       *outputPath,
		UserAgent:        *userAgent,
		UnlockPlatforms:  checkUnlock,
		UnlockTimeout:    *unlockTimeout,
	})
	if err != nil {
		log.Fatalf("create speed tester failed: %s", err)
	}
	effectiveMode := speedTester.Mode()
	resultFilter := newResultFilter(effectiveMode, parsedUnlockRequire...)
	stopper, err := newEarlyStopper(*earlyStop, resultFilter)
	if err != nil {
		log.Fatalf("create early stopper failed: %s", err)
	}

	allProxies, warnings, err := speedTester.LoadProxies()
	if err != nil {
		log.Fatalf("load proxies failed: %s", err)
	}
	if len(allProxies) == 0 {
		// Nothing would be tested, so say why instead of opening an empty TUI.
		printWarnings(warnings, maxPrintedWarnings)
		log.Fatalln("no proxies loaded, nothing to test")
	}

	outputMode := output.DetermineOutputMode(output.IsTerminalFile)

	if outputMode == output.OutputModeTSV {
		printWarnings(warnings, maxPrintedWarnings)
	}

	var tsvWriter *output.TSVWriter
	if outputMode == output.OutputModeTSV {
		var err error
		tsvWriter, err = output.NewTSVWriterWithUnlock(os.Stdout, effectiveMode, showUnlock)
		if err != nil {
			log.Fatalf("create TSV writer failed: %s", err)
		}
	}

	results := make([]*speedtester.Result, 0, len(allProxies))

	if outputMode == output.OutputModeInteractive {
		collectResults := *outputPath != ""
		// Run TUI for Interactive mode
		resultChannel := make(chan *speedtester.Result, len(allProxies)+1)
		var resultsMu sync.Mutex
		var activeRunDone <-chan struct{}
		setActiveRun := func(done <-chan struct{}) {
			resultsMu.Lock()
			activeRunDone = done
			resultsMu.Unlock()
		}
		storeFullRunResults := func(runResults []*speedtester.Result) {
			if !collectResults {
				return
			}
			resultsMu.Lock()
			results = runResults
			resultsMu.Unlock()
		}
		replaceStoredResult := func(result *speedtester.Result) {
			if !collectResults {
				return
			}
			resultsMu.Lock()
			defer resultsMu.Unlock()
			for i, existing := range results {
				if existing.ProxyName == result.ProxyName {
					results[i] = result
					return
				}
			}
			results = append(results, result)
		}
		startTestRun := func(proxies map[string]*speedtester.CProxy, replaceAll bool) {
			done := make(chan struct{})
			setActiveRun(done)
			var runStopper *earlyStopper
			if replaceAll {
				runStopper, _ = newEarlyStopper(*earlyStop, resultFilter)
			}
			go func() {
				defer close(done)
				runResults := make([]*speedtester.Result, 0, len(proxies))
				speedTester.TestProxiesUntil(proxies, func(result *speedtester.Result) bool {
					if replaceAll {
						runResults = append(runResults, result)
					} else {
						replaceStoredResult(result)
					}
					resultChannel <- result
					if runStopper != nil {
						return runStopper.ShouldContinue(result)
					}
					return true
				})
				if replaceAll {
					storeFullRunResults(runResults)
				}
				resultChannel <- nil
			}()
		}

		startTestRun(allProxies, true)

		// Create and run TUI
		model := tui.NewTUIModel(effectiveMode, len(allProxies), resultChannel)
		model.SetShowUnlock(showUnlock)
		model.SetWarnings(warnings)
		model.SetRetestCallbacks(
			func(_ chan<- *speedtester.Result) {
				startTestRun(allProxies, true)
			},
			func(name string, out chan<- *speedtester.Result) {
				proxy, ok := allProxies[name]
				if !ok {
					out <- nil
					return
				}
				startTestRun(map[string]*speedtester.CProxy{name: proxy}, false)
			},
		)
		p := tea.NewProgram(
			model,
			tea.WithAltScreen(),
			tea.WithMouseAllMotion(),
		)
		if _, err := p.Run(); err != nil {
			log.Fatalf("TUI failed: %s", err)
		}
		// The TUI only shows the first warnings, repeat the complete list once its screen is gone.
		printWarnings(warnings, maxPrintedWarnings)

		if !collectResults {
			return
		}

		resultsMu.Lock()
		done := activeRunDone
		resultsMu.Unlock()
		if done != nil {
			<-done
		}
		resultsMu.Lock()
		results = output.SortResults(results, effectiveMode)
		resultsMu.Unlock()
		err = saveConfig(results, resultFilter)
		if err != nil {
			log.Fatalf("save config file failed: %s", err)
		}
		fmt.Printf("\nsave config file to: %s\n", *outputPath)
		return
	}

	// TSV mode: collect results synchronously
	speedTester.TestProxiesUntil(allProxies, func(result *speedtester.Result) bool {
		results = append(results, result)

		if tsvWriter != nil {
			if err := tsvWriter.WriteRow(result, len(results)-1); err != nil {
				log.Printf("write TSV row failed: %s", err)
			}
		}
		return stopper.ShouldContinue(result)
	})

	results = output.SortResults(results, effectiveMode)

	if *outputPath != "" {
		err = saveConfig(results, resultFilter)
		if err != nil {
			log.Fatalf("save config file failed: %s", err)
		}
		fmt.Printf("\nsave config file to: %s\n", *outputPath)
	}
}

// maxPrintedWarnings keeps a subscription full of broken nodes from flooding
// the terminal.
const maxPrintedWarnings = 20

func printWarnings(warnings []string, limit int) {
	for _, warning := range warnings[:min(len(warnings), limit)] {
		log.Printf("warning: %s", warning)
	}
	if remaining := len(warnings) - limit; remaining > 0 {
		log.Printf("warning: ... and %d more", remaining)
	}
}

func saveConfig(results []*speedtester.Result, filter resultFilter) error {
	proxies := make([]map[string]any, 0)
	nameCount := make(map[string]int) // Track name usage to avoid duplicates

	for _, result := range results {
		if !filter.Match(result) {
			continue
		}

		proxyConfig := result.ProxyConfig
		if proxyConfig["name"] == nil || proxyConfig["server"] == nil {
			continue
		}
		if *renameNodes {
			originalName, _ := proxyConfig["name"].(string)
			countryCode := ""
			if location, err := ip.GetIPLocation(proxyConfig["server"].(string)); err == nil {
				countryCode = location.CountryCode
			}
			if countryCode == "" && *renameTemplate == "" {
				proxies = append(proxies, proxyConfig)
				continue
			}
			extra := ip.NodeNameData{OriginalName: originalName}
			if result.Unlock != nil {
				extra.Unlock = result.Unlock.Summary()
			}
			name, err := ip.GenerateNodeNameFromTemplate(*renameTemplate, countryCode, result.Latency, result.DownloadSpeed, result.UploadSpeed, nameCount, extra)
			if err != nil {
				log.Printf("rename template parse error: %s, use default name", err)
				if countryCode == "" {
					proxies = append(proxies, proxyConfig)
					continue
				}
				name = ip.GenerateNodeName(countryCode, result.Latency, result.DownloadSpeed, result.UploadSpeed, nameCount)
			}
			proxyConfig["name"] = name
		}
		proxies = append(proxies, proxyConfig)
	}

	config := &speedtester.RawConfig{
		Proxies: proxies,
	}
	yamlData, err := yaml.Marshal(config)
	if err != nil {
		return err
	}

	if err := os.WriteFile(*outputPath, yamlData, 0o644); err != nil {
		return err
	}
	outputFilename := filepath.Base(filepath.Clean(*outputPath))

	if *gistToken != "" && *gistAddress != "" {
		uploader := gist.NewUploader(nil)
		if err := uploader.UpdateFile(*gistToken, *gistAddress, outputFilename, yamlData); err != nil {
			log.Printf("update gist failed: %s", err)
		}
	}

	if *repoToken != "" && *repoAddress != "" {
		uploader := gist.NewUploader(nil)
		repositoryFilePath := strings.TrimSpace(*repoFilePath)
		if repositoryFilePath == "" {
			repositoryFilePath = outputFilename
		}
		if err := uploader.UpdateRepoFile(*repoToken, *repoAddress, repositoryFilePath, *repoBranch, yamlData); err != nil {
			log.Printf("update repo file failed: %s", err)
		}
	}

	return nil
}
