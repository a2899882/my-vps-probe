package main

import (
	"testing"
	"time"

	psnet "github.com/shirou/gopsutil/v3/net"
	"my-vps-probe/common"
)

func TestNetworkRatesIgnoreInterfaceHistoryAndKeepOtherDirection(t *testing.T) {
	tracker := networkTracker{}
	now := time.Now()
	tracker.observe([]psnet.IOCountersStat{{Name: "eth0", BytesRecv: 1000, BytesSent: 2000}}, "boot-a", now, &common.ServerStatus{})
	status := common.ServerStatus{}
	tracker.observe([]psnet.IOCountersStat{{Name: "eth0", BytesRecv: 50, BytesSent: 2200}, {Name: "veth0", BytesRecv: 500000, BytesSent: 1000000}}, "boot-a", now.Add(2*time.Second), &status)
	if status.NetInSpeed != 0 || status.NetOutSpeed != 100 {
		t.Fatalf("counter reset or new interface created rate spike: %+v", status)
	}
	if status.NetInTransfer != 500050 || len(status.NetCounters) != 2 {
		t.Fatal("raw system totals changed scope")
	}
	status = common.ServerStatus{}
	tracker.observe([]psnet.IOCountersStat{{Name: "eth0", BytesRecv: 100000, BytesSent: 200000}}, "boot-b", now.Add(4*time.Second), &status)
	if status.NetInSpeed != 0 || status.NetOutSpeed != 0 {
		t.Fatal("reboot created rate spike")
	}
}

func TestNetworkObserveExcludesLoopbackAndVirtualInterfaces(t *testing.T) {
	tracker := networkTracker{}
	now := time.Now()
	tracker.observe([]psnet.IOCountersStat{
		{Name: "eth0", BytesRecv: 1000, BytesSent: 2000},
		{Name: "lo", BytesRecv: 5000000, BytesSent: 5000000},
		{Name: "docker0", BytesRecv: 300000, BytesSent: 300000},
		{Name: "br-abc123", BytesRecv: 100000, BytesSent: 100000},
		{Name: "wg0", BytesRecv: 200000, BytesSent: 200000},
		{Name: "tun0", BytesRecv: 150000, BytesSent: 150000},
	}, "boot-1", now, &common.ServerStatus{})

	status := common.ServerStatus{}
	tracker.observe([]psnet.IOCountersStat{
		{Name: "eth0", BytesRecv: 3000, BytesSent: 5000},
		{Name: "lo", BytesRecv: 9000000, BytesSent: 9000000},
		{Name: "docker0", BytesRecv: 600000, BytesSent: 600000},
		{Name: "br-abc123", BytesRecv: 200000, BytesSent: 200000},
		{Name: "wg0", BytesRecv: 400000, BytesSent: 400000},
		{Name: "tun0", BytesRecv: 350000, BytesSent: 350000},
	}, "boot-1", now.Add(2*time.Second), &status)

	if status.NetInSpeed != 1000 || status.NetOutSpeed != 1500 {
		t.Fatalf("loopback/virtual NIC leaked into speed: in=%d out=%d", status.NetInSpeed, status.NetOutSpeed)
	}
	if status.NetInTransfer != 3000 || status.NetOutTransfer != 5000 || len(status.NetCounters) != 1 {
		t.Fatalf("loopback/virtual NIC leaked into totals: %+v", status)
	}
}
