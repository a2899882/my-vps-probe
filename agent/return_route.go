package main

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"my-vps-probe/common"
)

type routeHopInfo struct {
	IP  string
	ASN int
}

type returnRouteSampler struct {
	mu             sync.RWMutex
	running        bool
	lastRun        time.Time
	lastKey        string
	unknownRetries int
	results        []common.ReturnRouteResult
	asnCache       map[string]int
}

func newReturnRouteSampler() *returnRouteSampler {
	return &returnRouteSampler{
		asnCache: make(map[string]int),
	}
}

func returnRouteConfigKey(cfg common.ReturnRouteConfig) string {
	var b strings.Builder
	if cfg.Enabled {
		b.WriteString("1|")
	} else {
		b.WriteString("0|")
	}
	b.WriteString(strconv.Itoa(cfg.IntervalMinutes))
	b.WriteByte('|')
	for _, t := range cfg.Targets {
		if !common.BoolEnabled(t.Enabled) {
			continue
		}
		b.WriteString(t.Carrier)
		b.WriteByte(':')
		b.WriteString(t.Label)
		b.WriteByte(':')
		b.WriteString(t.Host)
		b.WriteByte(':')
		b.WriteString(common.NormalizeIPVersion(t.IPVersion))
		b.WriteByte(';')
	}
	return b.String()
}

func allReturnRoutesUnknown(results []common.ReturnRouteResult) bool {
	if len(results) == 0 {
		return false
	}
	for _, r := range results {
		if r.Line != "" && r.Line != "UNKNOWN" {
			return false
		}
	}
	return true
}

func (s *returnRouteSampler) resultsFor(cfg common.ReturnRouteConfig, now time.Time) []common.ReturnRouteResult {
	if !cfg.Enabled || len(cfg.Targets) == 0 {
		s.mu.Lock()
		s.results = nil
		s.lastKey = ""
		s.unknownRetries = 0
		s.mu.Unlock()
		return nil
	}
	interval := cfg.IntervalMinutes
	if interval < 5 || interval > 1440 {
		interval = 30
	}
	key := returnRouteConfigKey(cfg)

	s.mu.Lock()
	configChanged := s.lastKey != key
	if configChanged {
		s.unknownRetries = 0
	}
	retryDue := allReturnRoutesUnknown(s.results) && s.unknownRetries < 2 && !s.lastRun.IsZero() && now.Sub(s.lastRun) >= 2*time.Minute
	shouldRun := !s.running && (configChanged || s.lastRun.IsZero() || now.Sub(s.lastRun) >= time.Duration(interval)*time.Minute || retryDue)
	if shouldRun {
		s.running = true
		if retryDue && !configChanged {
			s.unknownRetries++
		}
		targets := append([]common.ReturnRouteTarget(nil), cfg.Targets...)
		go s.runProbe(targets, key)
	}
	out := make([]common.ReturnRouteResult, len(s.results))
	copy(out, s.results)
	s.mu.Unlock()
	return out
}

func (s *returnRouteSampler) runProbe(targets []common.ReturnRouteTarget, key string) {
	defer func() {
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	}()

	active := make([]common.ReturnRouteTarget, 0, len(targets))
	for _, t := range targets {
		if common.BoolEnabled(t.Enabled) && strings.TrimSpace(t.Host) != "" {
			active = append(active, t)
		}
	}
	results := make([]common.ReturnRouteResult, len(active))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 3)
	for i, target := range active {
		wg.Add(1)
		go func(idx int, t common.ReturnRouteTarget) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx] = s.probeTarget(t)
		}(i, target)
	}
	wg.Wait()

	s.mu.Lock()
	s.results = results
	s.lastRun = time.Now()
	s.lastKey = key
	if !allReturnRoutesUnknown(results) {
		s.unknownRetries = 0
	}
	s.mu.Unlock()
}

func (s *returnRouteSampler) evaluateIPs(ips []string, carrier string) (string, []string) {
	publicIPs := make([]string, 0, len(ips))
	for _, ipStr := range ips {
		if isPublicRouteIP(ipStr) {
			publicIPs = append(publicIPs, ipStr)
		}
	}
	asns := make([]int, len(publicIPs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, ipStr := range publicIPs {
		wg.Add(1)
		go func(idx int, addr string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			asns[idx] = s.lookupASN(addr)
		}(i, ipStr)
	}
	wg.Wait()

	hops := make([]routeHopInfo, 0, len(publicIPs))
	hopSummary := make([]string, 0, len(publicIPs))
	for i, ipStr := range publicIPs {
		asn := asns[i]
		hops = append(hops, routeHopInfo{IP: ipStr, ASN: asn})
		if len(hopSummary) < 12 {
			if asn > 0 {
				hopSummary = append(hopSummary, fmt.Sprintf("%s (AS%d)", ipStr, asn))
			} else {
				hopSummary = append(hopSummary, ipStr)
			}
		}
	}
	return classifyReturnRouteHopsForCarrier(hops, carrier), hopSummary
}

func resolveTargetOnce(rawHost, ipVer string) string {
	host, port := parseTargetHostPort(rawHost)
	if host == "" {
		return rawHost
	}
	if ip := net.ParseIP(host); ip != nil {
		return rawHost
	}
	ipNet := "ip4"
	if ipVer == "v6" {
		ipNet = "ip6"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, ipNet, host)
	if err != nil || len(ips) == 0 {
		return rawHost
	}
	return net.JoinHostPort(ips[0].String(), port)
}

// probeTarget tries TCP (configured port or 80) -> ICMP -> UDP in sequence,
// stopping as soon as a carrier backbone is identified. Using TCP first avoids
// cross-border ICMP/UDP rate-limiting and blackholing at domestic peering edges.
func (s *returnRouteSampler) probeTarget(t common.ReturnRouteTarget) common.ReturnRouteResult {
	ipVer := common.NormalizeIPVersion(t.IPVersion)
	carrier := strings.ToUpper(strings.TrimSpace(t.Carrier))
	bestLine := "UNKNOWN"
	var bestHops []string
	resolvedTarget := resolveTargetOnce(t.Host, ipVer)

	for _, mode := range []string{"tcp", "icmp", "udp"} {
		ips := traceRouteIPs(resolvedTarget, ipVer, mode)
		if len(ips) == 0 {
			continue
		}
		line, hopSummary := s.evaluateIPs(ips, carrier)
		if len(hopSummary) > len(bestHops) {
			bestHops = hopSummary
		}
		if line != "UNKNOWN" {
			bestLine = line
			bestHops = hopSummary
			break
		}
	}

	label := strings.TrimSpace(t.Label)
	if label == "" {
		switch carrier {
		case "CT":
			label = "电信回程"
		case "CU":
			label = "联通回程"
		case "CM":
			label = "移动回程"
		default:
			label = t.Carrier
		}
	}
	return common.ReturnRouteResult{
		Carrier:   carrier,
		Label:     label,
		IPVersion: ipVer,
		Line:      bestLine,
		CheckedAt: time.Now().Unix(),
		Hops:      bestHops,
	}
}

var routeIPv4Pattern = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
var routeIPv6Pattern = regexp.MustCompile(`\b(?:[0-9a-fA-F]{1,4}:){2,7}[0-9a-fA-F]{0,4}\b`)

func parseTargetHostPort(rawHost string) (string, string) {
	raw := strings.TrimSpace(rawHost)
	raw = strings.TrimPrefix(raw, "http://")
	raw = strings.TrimPrefix(raw, "https://")
	if idx := strings.Index(raw, "/"); idx != -1 {
		raw = raw[:idx]
	}
	host := raw
	port := "80"
	if h, p, err := net.SplitHostPort(raw); err == nil {
		host = h
		if strings.TrimSpace(p) != "" {
			port = strings.TrimSpace(p)
		}
	}
	host = strings.Trim(host, "[]")
	return host, port
}

func traceRouteIPs(rawHost, ipVersion, mode string) []string {
	host, port := parseTargetHostPort(rawHost)
	if host == "" {
		return nil
	}

	// Keep per-hop wait at 1s and max hops at 16 so traceroute completes well
	// before the 22s context deadline and flushes stdout cleanly.
	ctx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
	defer cancel()

	var out []byte
	var err error
	if ipVersion == "v6" {
		if bin, lookErr := exec.LookPath("traceroute"); lookErr == nil {
			args := []string{"-6", "-n", "-q", "1", "-w", "1", "-m", "16"}
			if mode == "icmp" {
				args = append(args, "-I")
			} else if mode == "tcp" {
				args = append(args, "-T", "-p", port)
			}
			args = append(args, host)
			out, err = exec.CommandContext(ctx, bin, args...).CombinedOutput()
		} else if mode == "udp" {
			if bin, lookErr := exec.LookPath("traceroute6"); lookErr == nil {
				out, err = exec.CommandContext(ctx, bin, "-n", "-q", "1", "-w", "1", "-m", "16", host).CombinedOutput()
			} else if bin, lookErr := exec.LookPath("tracepath6"); lookErr == nil {
				out, err = exec.CommandContext(ctx, bin, "-n", "-m", "16", host).CombinedOutput()
			}
		}
	} else {
		if bin, lookErr := exec.LookPath("traceroute"); lookErr == nil {
			args := []string{"-4", "-n", "-q", "1", "-w", "1", "-m", "16"}
			if mode == "icmp" {
				args = append(args, "-I")
			} else if mode == "tcp" {
				args = append(args, "-T", "-p", port)
			}
			args = append(args, host)
			out, err = exec.CommandContext(ctx, bin, args...).CombinedOutput()
			if err != nil && len(out) == 0 && mode == "udp" {
				out, err = exec.CommandContext(ctx, bin, "-n", "-q", "1", "-w", "1", "-m", "16", host).CombinedOutput()
			}
		} else if mode == "udp" {
			if bin, lookErr := exec.LookPath("tracepath"); lookErr == nil {
				out, err = exec.CommandContext(ctx, bin, "-n", "-m", "16", host).CombinedOutput()
			}
		}
	}
	if len(out) == 0 && err != nil {
		return nil
	}

	lines := strings.Split(string(out), "\n")
	seen := make(map[string]bool)
	var ips []string
	for idx, line := range lines {
		line = strings.TrimSpace(line)
		if idx == 0 && strings.HasPrefix(strings.ToLower(line), "traceroute") {
			continue
		}
		var match string
		if ipVersion == "v6" {
			for _, cand := range routeIPv6Pattern.FindAllString(line, -1) {
				if ip := net.ParseIP(cand); ip != nil && ip.To4() == nil {
					match = ip.String()
					break
				}
			}
		} else {
			for _, cand := range routeIPv4Pattern.FindAllString(line, -1) {
				if ip := net.ParseIP(cand); ip != nil && ip.To4() != nil {
					match = ip.String()
					break
				}
			}
		}
		if match != "" && !seen[match] {
			seen[match] = true
			ips = append(ips, match)
		}
	}
	return ips
}

func isPublicRouteIP(raw string) bool {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 100 && v4[1]&0xc0 == 0x40 {
			return false
		}
	}
	return true
}

func (s *returnRouteSampler) lookupASN(ipStr string) int {
	s.mu.RLock()
	if cached, ok := s.asnCache[ipStr]; ok {
		s.mu.RUnlock()
		return cached
	}
	s.mu.RUnlock()

	asn := queryCymruASN(ipStr)
	s.mu.Lock()
	if len(s.asnCache) > 2048 {
		s.asnCache = make(map[string]int)
	}
	s.asnCache[ipStr] = asn
	s.mu.Unlock()
	return asn
}

func isKnownCarrierASN(asn int) bool {
	switch asn {
	case 4809, 23764, 4134, 4812, 9929, 10099, 4837, 58807, 58453, 9808, 56040, 56041, 56046:
		return true
	default:
		return false
	}
}

func queryCymruASN(ipStr string) int {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return 0
	}
	var queryName string
	if v4 := ip.To4(); v4 != nil {
		queryName = fmt.Sprintf("%d.%d.%d.%d.origin.asn.cymru.com", v4[3], v4[2], v4[1], v4[0])
	} else {
		v6 := ip.To16()
		if v6 == nil {
			return 0
		}
		nibbles := make([]string, 0, 32)
		for i := len(v6) - 1; i >= 0; i-- {
			nibbles = append(nibbles, fmt.Sprintf("%x", v6[i]&0x0f))
			nibbles = append(nibbles, fmt.Sprintf("%x", v6[i]>>4))
		}
		queryName = strings.Join(nibbles, ".") + ".origin6.asn.cymru.com"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	txts, err := net.DefaultResolver.LookupTXT(ctx, queryName)
	if err != nil || len(txts) == 0 {
		return 0
	}
	parts := strings.Split(txts[0], "|")
	if len(parts) == 0 {
		return 0
	}
	fields := strings.Fields(strings.TrimSpace(parts[0]))
	if len(fields) == 0 {
		return 0
	}
	firstValid := 0
	for _, f := range fields {
		asn, err := strconv.Atoi(f)
		if err != nil || asn <= 0 {
			continue
		}
		if firstValid == 0 {
			firstValid = asn
		}
		if isKnownCarrierASN(asn) {
			return asn
		}
	}
	return firstValid
}

func classifyReturnRouteHops(hops []routeHopInfo) string {
	return classifyReturnRouteHopsForCarrier(hops, "")
}

func classifyReturnRouteHopsForCarrier(hops []routeHopInfo, carrier string) string {
	if len(hops) == 0 {
		return "UNKNOWN"
	}
	c := strings.ToUpper(strings.TrimSpace(carrier))

	hasCUG := false
	has9929 := false
	has4837 := false
	has5943 := false
	for _, h := range hops {
		if h.ASN == 10099 {
			hasCUG = true
		}
		if h.ASN == 9929 || (h.ASN == 0 && isPrefixMatch(h.IP, "218.105.", "210.51.", "210.13.")) {
			has9929 = true
		}
		if h.ASN == 4837 || (h.ASN == 0 && isPrefixMatch(h.IP, "219.158.")) {
			has4837 = true
		}
		if h.ASN == 4809 || isPrefixMatch(h.IP, "59.43.") {
			has5943 = true
		}
	}

	for _, h := range hops {
		if h.ASN == 10099 {
			if has9929 {
				return "CUG VIP"
			}
			if has4837 {
				return "CUG"
			}
		}
		if h.ASN == 9929 || (h.ASN == 0 && isPrefixMatch(h.IP, "218.105.", "210.51.", "210.13.")) {
			if hasCUG {
				return "CUG VIP"
			}
			return "9929"
		}
	}

	// Check explicit AS58807 (CMIN2) across all hops before AS58453 (CMI).
	// Only fall back to 223.120./58.254. prefixes when ASN lookup returned 0,
	// because 223.120.0.0/16 contains both AS58453 (CMI) and AS58807 (CMIN2).
	for _, h := range hops {
		if h.ASN == 58807 || (h.ASN == 0 && isPrefixMatch(h.IP, "223.120.", "58.254.")) {
			return "CMIN2"
		}
	}
	for _, h := range hops {
		if h.ASN == 58453 || (h.ASN == 0 && isPrefixMatch(h.IP, "223.118.", "223.119.")) {
			return "CMI"
		}
	}

	firstCN2 := -1
	for i, h := range hops {
		if h.ASN == 4809 || isPrefixMatch(h.IP, "59.43.") {
			firstCN2 = i
			break
		}
	}
	if firstCN2 >= 0 {
		for i := 0; i < firstCN2; i++ {
			if hops[i].ASN == 23764 {
				return "CN2 GIA"
			}
		}
		cn2Count := 0
		backbone163After := 0
		for i := firstCN2; i < len(hops); i++ {
			if hops[i].ASN == 4809 || isPrefixMatch(hops[i].IP, "59.43.") {
				cn2Count++
			}
			if i > firstCN2 && isPrefixMatch(hops[i].IP, "202.97.") {
				backbone163After++
			}
		}
		if backbone163After >= 2 {
			return "CN2 GT"
		}
		if cn2Count >= 2 || backbone163After == 0 {
			return "CN2 GIA"
		}
		return "CN2 GT"
	}

	for _, h := range hops {
		if h.ASN == 4134 || h.ASN == 4812 || isPrefixMatch(h.IP, "202.97.") {
			if !has5943 && len(hops) <= 3 {
				return "UNKNOWN"
			}
			return "163"
		}
		if h.ASN == 4837 || isPrefixMatch(h.IP, "219.158.") {
			if c == "CU" && len(hops) <= 5 {
				return "UNKNOWN"
			}
			return "4837"
		}
		if h.ASN == 9808 || h.ASN == 56040 || h.ASN == 56041 || h.ASN == 56046 || isPrefixMatch(h.IP, "221.183.", "221.176.") {
			if c == "CM" && len(hops) <= 4 {
				return "UNKNOWN"
			}
			return "CMNET"
		}
	}
	return "UNKNOWN"
}

func isPrefixMatch(ip string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(ip, p) {
			return true
		}
	}
	return false
}
