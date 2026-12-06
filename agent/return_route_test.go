package main

import "testing"

func TestParseTargetHostPort(t *testing.T) {
	host, port := parseTargetHostPort("gd-foshan-cu-v4.ip.zstaticcdn.com:443")
	if host != "gd-foshan-cu-v4.ip.zstaticcdn.com" || port != "443" {
		t.Fatalf("got host=%q port=%q", host, port)
	}
	host, port = parseTargetHostPort("gd-shenzhen-ct-v4.ip.zstaticcdn.com")
	if host != "gd-shenzhen-ct-v4.ip.zstaticcdn.com" || port != "80" {
		t.Fatalf("default port mismatch: host=%q port=%q", host, port)
	}
	host, port = parseTargetHostPort("[240e::1]:8443")
	if host != "240e::1" || port != "8443" {
		t.Fatalf("ipv6 host/port mismatch: host=%q port=%q", host, port)
	}
}

func TestClassifyReturnRouteIncompleteTraceGuards(t *testing.T) {
	// Truncated Unicom trace where 59.43 hops drop probes and only 5 hops appear
	truncatedCU := []routeHopInfo{
		{IP: "104.233.151.254", ASN: 54600},
		{IP: "137.175.0.61", ASN: 54600},
		{IP: "207.254.191.13", ASN: 19174},
		{IP: "219.158.3.145", ASN: 4837},
		{IP: "120.87.97.3", ASN: 17816},
	}
	if got := classifyReturnRouteHopsForCarrier(truncatedCU, "CU"); got != "UNKNOWN" {
		t.Fatalf("expected UNKNOWN for truncated CU trace, got %s", got)
	}

	// Full Unicom 4837 trace (>= 6 public hops) should still classify as 4837
	full4837 := append([]routeHopInfo{{IP: "219.158.113.1", ASN: 4837}}, truncatedCU...)
	if got := classifyReturnRouteHopsForCarrier(full4837, "CU"); got != "4837" {
		t.Fatalf("expected 4837 for complete CU trace, got %s", got)
	}

	// CMIN2 prefix 223.120.x.x even when ASN lookup times out (ASN=0)
	cmin2NoASN := []routeHopInfo{
		{IP: "193.41.250.250", ASN: 0},
		{IP: "223.120.197.1", ASN: 0},
		{IP: "223.120.161.5", ASN: 0},
		{IP: "221.183.92.121", ASN: 9808},
	}
	if got := classifyReturnRouteHopsForCarrier(cmin2NoASN, "CM"); got != "CMIN2" {
		t.Fatalf("expected CMIN2 for 223.120.x.x without ASN, got %s", got)
	}
}
