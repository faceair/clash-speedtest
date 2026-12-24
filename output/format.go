package output

import (
	"fmt"
	"sort"

	"github.com/faceair/clash-speedtest/speedtester"
)

// GetHeaders returns table headers based on speed mode.
// fast: ID, Name, Type, Latency
// download: ID, Name, Type, Latency, Jitter, Packet Loss, Download Speed
// full: ID, Name, Type, Latency, Jitter, Packet Loss, Download Speed, Upload Speed
func GetHeaders(mode speedtester.SpeedMode) []string {
	return GetHeadersWithUnlock(mode, false)
}

// GetHeadersWithUnlock returns table headers and optionally appends the unlock summary column.
func GetHeadersWithUnlock(mode speedtester.SpeedMode, showUnlock bool) []string {
	var headers []string
	if mode.IsFast() {
		headers = []string{
			"序号",
			"节点名称",
			"类型",
			"延迟",
		}
	} else {
		headers = []string{
			"序号",
			"节点名称",
			"类型",
			"延迟",
			"抖动",
			"丢包率",
			"下载速度",
		}
		if mode.UploadEnabled() {
			headers = append(headers, "上传速度")
		}
	}
	if showUnlock {
		headers = append(headers, "解锁")
	}
	return headers
}

// FormatRow formats a single result row without ANSI colors.
// Returns plain text strings using speedtester.Result's Format* methods.
func FormatRow(result *speedtester.Result, mode speedtester.SpeedMode, index int) []string {
	return FormatRowWithUnlock(result, mode, index, false)
}

// FormatRowWithUnlock formats a single result row and optionally appends the compact unlock summary.
func FormatRowWithUnlock(result *speedtester.Result, mode speedtester.SpeedMode, index int, showUnlock bool) []string {
	idStr := fmt.Sprintf("%d.", index+1)

	var row []string
	if mode.IsFast() {
		row = []string{
			idStr,
			result.ProxyName,
			result.ProxyType,
			result.FormatLatency(),
		}
	} else {
		row = []string{
			idStr,
			result.ProxyName,
			result.ProxyType,
			result.FormatLatency(),
			result.FormatJitter(),
			result.FormatPacketLoss(),
			result.FormatDownloadSpeed(),
		}
		if mode.UploadEnabled() {
			row = append(row, result.FormatUploadSpeed())
		}
	}
	if showUnlock {
		row = append(row, result.FormatUnlock())
	}
	return row
}

// SortResults sorts results based on speed mode.
// fast: latency ascending (lower is better)
// download/full: download speed descending (higher is better)
func SortResults(results []*speedtester.Result, mode speedtester.SpeedMode) []*speedtester.Result {
	if mode.IsFast() {
		sort.Slice(results, func(i, j int) bool {
			return results[i].Latency < results[j].Latency
		})
	} else {
		sort.Slice(results, func(i, j int) bool {
			return results[i].DownloadSpeed > results[j].DownloadSpeed
		})
	}
	return results
}
