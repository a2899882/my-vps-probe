package main

import (
	"testing"
	"time"

	"my-vps-probe/common"
)

func TestReturnRouteMonitorDebounceAndAlert(t *testing.T) {
	m := returnRouteStateMonitor{states: make(map[string]*routeTrackState)}
	node := common.NodeConfig{ID: "us-1", Name: "US GIA", Group: "US优化"}
	cfg := common.ReturnRouteConfig{Enabled: true, IntervalMinutes: 30, NotifyChange: true, ConfirmCount: 2}
	now := time.Unix(1700000000, 0)

	// Initial baseline
	m.observe(node, []common.ReturnRouteResult{{Carrier: "CT", Label: "电信回程", IPVersion: "v4", Line: "CN2 GIA", CheckedAt: 100}}, cfg, now)
	if alerts := m.drainAlerts(); len(alerts) != 0 {
		t.Fatalf("baseline should not alert, got %+v", alerts)
	}

	// Single transient change should not trigger yet
	m.observe(node, []common.ReturnRouteResult{{Carrier: "CT", Label: "电信回程", IPVersion: "v4", Line: "163", CheckedAt: 200}}, cfg, now.Add(time.Minute))
	if alerts := m.drainAlerts(); len(alerts) != 0 {
		t.Fatalf("unconfirmed single change should not alert, got %+v", alerts)
	}

	// Second consecutive observation confirms change and queues alert
	m.observe(node, []common.ReturnRouteResult{{Carrier: "CT", Label: "电信回程", IPVersion: "v4", Line: "163", CheckedAt: 300}}, cfg, now.Add(2*time.Minute))
	alerts := m.drainAlerts()
	if len(alerts) != 1 || alerts[0].OldLine != "CN2 GIA" || alerts[0].NewLine != "163" {
		t.Fatalf("expected confirmed route change alert, got %+v", alerts)
	}

	enriched := m.enrich("us-1", []common.ReturnRouteResult{{Carrier: "CT", Label: "电信回程", IPVersion: "v4", Line: "163", CheckedAt: 300}})
	if len(enriched) != 1 || enriched[0].PrevLine != "CN2 GIA" || enriched[0].ChangedAt == 0 {
		t.Fatalf("expected enriched prev_line and changed_at, got %+v", enriched)
	}
}

func TestReturnRouteForNodeFilter(t *testing.T) {
	cfg := common.ReturnRouteConfig{
		Enabled: true,
		NodeIDs: []string{"us-1"},
		Targets: defaultReturnRouteTargets(),
	}
	allowed := returnRouteForNode(cfg, "us-1")
	if !allowed.Enabled || len(allowed.Targets) != 3 {
		t.Fatalf("expected enabled with 3 targets for us-1, got %+v", allowed)
	}
	skipped := returnRouteForNode(cfg, "nat-2")
	if skipped.Enabled || len(skipped.Targets) != 0 {
		t.Fatalf("expected disabled with 0 targets for nat-2, got %+v", skipped)
	}
}

func TestReturnRouteUnknownDoesNotCorruptBaselineOrDebounce(t *testing.T) {
	m := returnRouteStateMonitor{states: make(map[string]*routeTrackState)}
	node := common.NodeConfig{ID: "rak-3", Name: "rak cn2 03", Group: "US中转"}
	cfg := common.ReturnRouteConfig{Enabled: true, IntervalMinutes: 30, NotifyChange: true, ConfirmCount: 3}
	now := time.Unix(1700001000, 0)

	// Initial UNKNOWN probe should not lock baseline
	m.observe(node, []common.ReturnRouteResult{{Carrier: "CU", Label: "联通回程", IPVersion: "v4", Line: "UNKNOWN", CheckedAt: 100}}, cfg, now)
	if _, exists := m.states[routeStateKey("rak-3", "CU", "v4")]; exists {
		t.Fatal("initial UNKNOWN should not lock baseline")
	}

	// First valid probe sets baseline silently
	m.observe(node, []common.ReturnRouteResult{{Carrier: "CU", Label: "联通回程", IPVersion: "v4", Line: "CN2 GIA", CheckedAt: 200}}, cfg, now.Add(time.Minute))
	if alerts := m.drainAlerts(); len(alerts) != 0 {
		t.Fatalf("valid baseline after UNKNOWN should not alert, got %+v", alerts)
	}

	// Repeated UNKNOWN probes during peak congestion must preserve CN2 GIA without alerting
	m.observe(node, []common.ReturnRouteResult{{Carrier: "CU", Label: "联通回程", IPVersion: "v4", Line: "UNKNOWN", CheckedAt: 300}}, cfg, now.Add(2*time.Minute))
	m.observe(node, []common.ReturnRouteResult{{Carrier: "CU", Label: "联通回程", IPVersion: "v4", Line: "UNKNOWN", CheckedAt: 400}}, cfg, now.Add(3*time.Minute))
	if alerts := m.drainAlerts(); len(alerts) != 0 {
		t.Fatalf("UNKNOWN probes should never alert, got %+v", alerts)
	}
	enriched := m.enrich("rak-3", []common.ReturnRouteResult{{Carrier: "CU", Label: "联通回程", IPVersion: "v4", Line: "UNKNOWN", CheckedAt: 400}})
	if len(enriched) != 1 || enriched[0].Line != "CN2 GIA" {
		t.Fatalf("expected enriched line to preserve CN2 GIA, got %+v", enriched)
	}
}
