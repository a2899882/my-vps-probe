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
	m.observe(node, []common.ReturnRouteResult{{Carrier: "CT", Label: "电信回程", IPVersion: "v4", Line: "CN2 GIA", CheckedAt: 100, Hops: []string{"59.43.1.1"}}}, cfg, now)
	if alerts := m.drainAlerts(); len(alerts) != 0 {
		t.Fatalf("baseline should not alert, got %+v", alerts)
	}

	// Single transient change should not trigger yet, and enrich must keep confirmed hops
	m.observe(node, []common.ReturnRouteResult{{Carrier: "CT", Label: "电信回程", IPVersion: "v4", Line: "163", CheckedAt: 200, Hops: []string{"202.97.1.1"}}}, cfg, now.Add(time.Minute))
	if alerts := m.drainAlerts(); len(alerts) != 0 {
		t.Fatalf("unconfirmed single change should not alert, got %+v", alerts)
	}
	pendingEnrich := m.enrich("us-1", []common.ReturnRouteResult{{Carrier: "CT", Label: "电信回程", IPVersion: "v4", Line: "163", CheckedAt: 200, Hops: []string{"202.97.1.1"}}})
	if len(pendingEnrich) != 1 || pendingEnrich[0].Line != "CN2 GIA" || len(pendingEnrich[0].Hops) != 1 || pendingEnrich[0].Hops[0] != "59.43.1.1" {
		t.Fatalf("unconfirmed probe leaked mismatched hops/line: %+v", pendingEnrich)
	}
	if pendingEnrich[0].CandidateLine != "163" || pendingEnrich[0].CandidateHits != 1 || pendingEnrich[0].ConfirmCount != 2 {
		t.Fatalf("expected candidate metadata, got %+v", pendingEnrich[0])
	}

	// Second consecutive observation confirms change and queues alert
	m.observe(node, []common.ReturnRouteResult{{Carrier: "CT", Label: "电信回程", IPVersion: "v4", Line: "163", CheckedAt: 300, Hops: []string{"202.97.1.1"}}}, cfg, now.Add(2*time.Minute))
	alerts := m.drainAlerts()
	if len(alerts) != 1 || alerts[0].OldLine != "CN2 GIA" || alerts[0].NewLine != "163" {
		t.Fatalf("expected confirmed route change alert, got %+v", alerts)
	}

	enriched := m.enrich("us-1", []common.ReturnRouteResult{{Carrier: "CT", Label: "电信回程", IPVersion: "v4", Line: "163", CheckedAt: 300, Hops: []string{"202.97.1.1"}}})
	if len(enriched) != 1 || enriched[0].PrevLine != "CN2 GIA" || enriched[0].ChangedAt == 0 || enriched[0].CandidateLine != "" {
		t.Fatalf("expected enriched prev_line and changed_at, got %+v", enriched)
	}
}

func TestReturnRouteMultiTargetSameCarrierDoesNotCollide(t *testing.T) {
	m := returnRouteStateMonitor{states: make(map[string]*routeTrackState)}
	node := common.NodeConfig{ID: "bwh-1", Name: "瓦工", Group: "US中转"}
	cfg := common.ReturnRouteConfig{Enabled: true, IntervalMinutes: 30, NotifyChange: true, ConfirmCount: 2}
	now := time.Unix(1700002000, 0)

	for i := 1; i <= 3; i++ {
		m.observe(node, []common.ReturnRouteResult{
			{Carrier: "CM", Label: "广东移动", IPVersion: "v4", Line: "CMI", CheckedAt: int64(i * 100)},
			{Carrier: "CM", Label: "上海移动", IPVersion: "v4", Line: "9929", CheckedAt: int64(i * 100)},
		}, cfg, now.Add(time.Duration(i)*time.Minute))
	}
	if alerts := m.drainAlerts(); len(alerts) != 0 {
		t.Fatalf("distinct labels on same carrier should not collide or alert, got %+v", alerts)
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
	if _, exists := m.states[routeStateKey("rak-3", "CU", "v4", "联通回程")]; exists {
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
