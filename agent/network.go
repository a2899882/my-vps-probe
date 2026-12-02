package main

import (
	"strings"
	"time"

	psnet "github.com/shirou/gopsutil/v3/net"
	"my-vps-probe/common"
)

type networkTracker struct {
	at       time.Time
	bootID   string
	counters map[string]common.NetCounter
}

var ignoredInterfacePrefixes = []string{
	"docker", "br-", "virbr", "cni", "flannel", "cali", "cilium",
	"kube", "podman", "tailscale", "wg", "utun", "tun", "tap", "zt", "ifb", "dummy",
}

func isLoopbackInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower == "lo" || lower == "lo0"
}

func shouldIgnoreInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" || isLoopbackInterface(lower) {
		return true
	}
	for _, prefix := range ignoredInterfacePrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func selectActiveInterfaces(counters []psnet.IOCountersStat) []psnet.IOCountersStat {
	selected := make([]psnet.IOCountersStat, 0, len(counters))
	for _, c := range counters {
		if !shouldIgnoreInterface(c.Name) {
			selected = append(selected, c)
		}
	}
	if len(selected) > 0 {
		return selected
	}
	// Fallback: never drop all interfaces on unusual virtual hosts, but always exclude loopback.
	for _, c := range counters {
		if !isLoopbackInterface(c.Name) {
			selected = append(selected, c)
		}
	}
	return selected
}

func (t *networkTracker) observe(counters []psnet.IOCountersStat, bootID string, now time.Time, status *common.ServerStatus) {
	active := selectActiveInterfaces(counters)
	current := make(map[string]common.NetCounter, len(active))
	var inDelta, outDelta uint64
	for _, c := range active {
		counter := common.NetCounter{Name: c.Name, In: c.BytesRecv, Out: c.BytesSent}
		current[c.Name] = counter
		status.NetInTransfer += counter.In
		status.NetOutTransfer += counter.Out
		status.NetCounters = append(status.NetCounters, counter)
		if previous, ok := t.counters[c.Name]; ok {
			if counter.In >= previous.In {
				inDelta += counter.In - previous.In
			}
			if counter.Out >= previous.Out {
				outDelta += counter.Out - previous.Out
			}
		}
	}
	seconds := now.Sub(t.at).Seconds()
	reboot := bootID != "" && t.bootID != "" && bootID != t.bootID
	if !t.at.IsZero() && seconds > 0 && !reboot {
		status.NetInSpeed = uint64(float64(inDelta) / seconds)
		status.NetOutSpeed = uint64(float64(outDelta) / seconds)
	}
	t.at, t.bootID, t.counters = now, bootID, current
}
