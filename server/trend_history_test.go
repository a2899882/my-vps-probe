package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"my-vps-probe/common"
)

func trendTestState(t *testing.T) {
	t.Helper()
	old := appConfig
	appConfig = validTestConfig()
	appConfig.PingTasks = []common.PingTask{{Name: "TCP"}}
	trendCache.Lock()
	trendCache.entries = make(map[string]trendCacheEntry)
	trendCache.Unlock()
	t.Cleanup(func() {
		appConfig = old
		trendCache.Lock()
		trendCache.entries = make(map[string]trendCacheEntry)
		trendCache.Unlock()
	})
}

func TestTrendHistoryBoundsPayloadAndPreservesPeaksAndArchive(t *testing.T) {
	database := notificationTestDB(t)
	trendTestState(t)
	_, err := database.Exec(`CREATE TABLE resource_history(timestamp DATETIME,server_id TEXT,cpu_usage REAL,mem_used INTEGER,mem_total INTEGER,disk_used INTEGER,disk_total INTEGER,swap_used INTEGER,swap_total INTEGER,load_1 REAL,net_in_speed INTEGER,net_out_speed INTEGER,tcp_connections INTEGER,udp_connections INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := database.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	resource, err := tx.Prepare(`INSERT INTO resource_history VALUES (?,'node-1',?,40,100,60,100,0,0,0.5,100,200,10,2)`)
	if err != nil {
		t.Fatal(err)
	}
	defer resource.Close()
	ping, err := tx.Prepare(`INSERT INTO ping_history(timestamp,server_id,target_name,delay,loss_rate) VALUES (?,'node-1','TCP',0,25)`)
	if err != nil {
		t.Fatal(err)
	}
	defer ping.Close()
	now := time.Now().UTC().Truncate(time.Minute)
	for i := 1; i <= 10000; i++ {
		ts := now.Add(-time.Duration(i) * time.Minute).Format("2006-01-02 15:04:05")
		cpu := 12
		if i == 5000 {
			cpu = 99
		}
		if _, err := resource.Exec(ts, cpu); err != nil {
			t.Fatal(err)
		}
		if _, err := ping.Exec(ts); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"resource", "ping"} {
		w := httptest.NewRecorder()
		trendHistoryHandler(kind)(w, httptest.NewRequest("GET", "/api/"+kind+"_history?server_id=node-1&hours=168", nil))
		if w.Code != 200 {
			t.Fatalf("%s history: %d %s", kind, w.Code, w.Body.String())
		}
		var points []map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &points); err != nil {
			t.Fatal(err)
		}
		if len(points) > trendPointLimit || len(points) < 400 {
			t.Fatalf("unbounded/unexpected response: %s %d", kind, len(points))
		}
		peak := false
		for _, p := range points {
			if p["step_seconds"] != float64(trendStep(168)) {
				t.Fatal("missing resolution metadata")
			}
			if kind == "resource" && p["cpu_usage"] == float64(99) {
				peak = true
			}
			if kind == "ping" && (p["delay"] != float64(0) || p["loss"] != float64(25)) {
				t.Fatalf("zero-ms or partial loss corrupted: %+v", p)
			}
		}
		if kind == "resource" && !peak {
			t.Fatal("aggregation lost CPU spike")
		}
		var count int
		if err := database.QueryRow("SELECT COUNT(*) FROM " + kind + "_history").Scan(&count); err != nil || count != 10000 {
			t.Fatal("archive modified")
		}
	}
	w := httptest.NewRecorder()
	trendHistoryHandler("resource")(w, httptest.NewRequest("GET", "/api/resource_history?server_id=node-1&hours=0.25", nil))
	var short []interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &short); err != nil || len(short) == 0 || len(short) > 15 {
		t.Fatalf("realtime range incorrectly expands to 1h: %d %v", len(short), err)
	}
}

func TestTrendErrorsAreNotDisguisedAsMissingSamples(t *testing.T) {
	database := notificationTestDB(t)
	trendTestState(t)
	for _, tc := range []struct {
		method, query string
		want          int
	}{{"POST", "node-1", 405}, {"GET", "unknown", 404}} {
		w := httptest.NewRecorder()
		trendHistoryHandler("ping")(w, httptest.NewRequest(tc.method, "/api/ping_history?server_id="+tc.query, nil))
		if w.Code != tc.want {
			t.Fatalf("%+v: %d", tc, w.Code)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := httptest.NewRecorder()
	trendHistoryHandler("ping")(w, httptest.NewRequest("GET", "/api/ping_history?server_id=node-1&hours=1", nil).WithContext(ctx))
	if w.Code != 503 {
		t.Fatalf("cancelled query returned fabricated empty history: %d", w.Code)
	}
	database.Close()
	w = httptest.NewRecorder()
	trendHistoryHandler("ping")(w, httptest.NewRequest("GET", "/api/ping_history?server_id=node-1&hours=NaN", nil))
	if w.Code != 503 {
		t.Fatalf("database failure hidden: %d", w.Code)
	}
}

func TestTrendCacheHasMemoryAndEntryLimits(t *testing.T) {
	trendTestState(t)
	now := time.Now()
	for i := 0; i < 60; i++ {
		cacheTrend(fmt.Sprint(i), trendCacheEntry{at: now.Add(time.Duration(i)), data: make([]byte, 200000)})
	}
	total := 0
	for _, entry := range trendCache.entries {
		total += len(entry.data)
	}
	if total > 4<<20 || len(trendCache.entries) > 32 {
		t.Fatalf("cache grew unbounded: %d bytes, %d entries", total, len(trendCache.entries))
	}
	if _, ok := cachedTrend("59", now.Add(time.Minute)); ok {
		t.Fatal("expired history reused")
	}
}

func TestResourceTrendShortWindowsUseDatabaseClockWithoutMisleadingSingleton(t *testing.T) {
	database := notificationTestDB(t)
	trendTestState(t)
	if _, err := database.Exec(`CREATE TABLE resource_history(timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,server_id TEXT,cpu_usage REAL,mem_used INTEGER,mem_total INTEGER,disk_used INTEGER,disk_total INTEGER,swap_used INTEGER,swap_total INTEGER,load_1 REAL,net_in_speed INTEGER,net_out_speed INTEGER,tcp_connections INTEGER,udp_connections INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO resource_history(server_id,cpu_usage,mem_used,mem_total,disk_used,disk_total,swap_used,swap_total,load_1,net_in_speed,net_out_speed,tcp_connections,udp_connections) VALUES ('node-1',17,30,100,40,100,0,0,.2,100,200,10,2)`); err != nil {
		t.Fatal(err)
	}
	for _, hours := range []string{"0.25", "1", "4"} {
		w := httptest.NewRecorder()
		trendHistoryHandler("resource")(w, httptest.NewRequest("GET", "/api/resource_history?server_id=node-1&hours="+hours, nil))
		if w.Code != 200 {
			t.Fatalf("%sh: %d %s", hours, w.Code, w.Body.String())
		}
		var points []map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &points); err != nil || len(points) == 0 {
			t.Fatalf("%sh omitted a row written by SQLite's current clock: %v / %s", hours, err, w.Body.String())
		}
	}

	trendCache.Lock()
	trendCache.entries = make(map[string]trendCacheEntry)
	trendCache.Unlock()
	if _, err := database.Exec(`DELETE FROM resource_history`); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	mapMutex.Lock()
	oldStatuses := serverStatusMap
	serverStatusMap = map[string]common.ServerStatus{"node-1": {
		IsOnline: true, LastReport: now.Unix(), CPUUsage: 23, MemUsed: 50, MemTotal: 100,
		DiskUsed: 25, DiskTotal: 100, Load1: .4, NetInSpeed: 300, NetOutSpeed: 400,
		TCPConnections: 12, UDPConnections: 3,
	}}
	mapMutex.Unlock()
	t.Cleanup(func() {
		mapMutex.Lock()
		serverStatusMap = oldStatuses
		mapMutex.Unlock()
	})
	w := httptest.NewRecorder()
	trendHistoryHandler("resource")(w, httptest.NewRequest("GET", "/api/resource_history?server_id=node-1&hours=0.25", nil))
	var live []map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &live); err != nil || len(live) != 0 {
		t.Fatalf("fresh node fabricated a one-point trend: %v / %s", err, w.Body.String())
	}
}

func TestSubMinuteLivePingTrendAndPendingMinuteMerge(t *testing.T) {
	notificationTestDB(t)
	trendTestState(t)
	enabledTrue, enabledFalse := true, false
	appConfig.Ping = common.PingConfig{EnableV4: &enabledTrue, EnableV6: &enabledTrue, IntervalSeconds: 10}
	appConfig.PingTasks = []common.PingTask{
		{Name: "深圳电信", IPVersion: "v4", Enabled: &enabledTrue},
		{Name: "广东联通", IPVersion: "v4", Enabled: &enabledTrue},
		{Name: "停用目标", IPVersion: "v4", Enabled: &enabledFalse},
	}
	now := time.Now().UTC().Truncate(10 * time.Second)
	for i := 3; i >= 1; i-- {
		ts := now.Add(-time.Duration(i*10) * time.Second)
		recordPingSamples("node-1", []common.PingResult{
			{TargetName: "深圳电信", IPVersion: "v4", CurrentDelay: 120 + float64(i), SampledAt: ts.Unix()},
			{TargetName: "广东联通", IPVersion: "v4", CurrentDelay: 160 + float64(i), SampledAt: ts.Unix()},
			{TargetName: "停用目标", IPVersion: "v4", CurrentDelay: 99, SampledAt: ts.Unix()},
		}, ts)
	}

	w := httptest.NewRecorder()
	trendHistoryHandler("ping")(w, httptest.NewRequest("GET", "/api/ping_history?server_id=node-1&hours=0.25", nil))
	if w.Code != 200 {
		t.Fatalf("live ping trend failed: %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-History-Step-Seconds"); got != "10" {
		t.Fatalf("X-History-Step-Seconds = %q, want 10", got)
	}
	var livePts []map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &livePts); err != nil {
		t.Fatal(err)
	}
	if len(livePts) != 6 {
		t.Fatalf("expected 6 sub-minute points, got %d: %+v", len(livePts), livePts)
	}
	if livePts[0]["target"] != "深圳电信" || livePts[1]["target"] != "广东联通" {
		t.Fatalf("target order not preserved: %v, %v", livePts[0]["target"], livePts[1]["target"])
	}

	w1h := httptest.NewRecorder()
	trendHistoryHandler("ping")(w1h, httptest.NewRequest("GET", "/api/ping_history?server_id=node-1&hours=1", nil))
	if w1h.Code != 200 {
		t.Fatalf("1h ping trend failed: %d %s", w1h.Code, w1h.Body.String())
	}
	var hourPts []map[string]interface{}
	if err := json.Unmarshal(w1h.Body.Bytes(), &hourPts); err != nil {
		t.Fatal(err)
	}
	if len(hourPts) < 2 {
		t.Fatalf("expected pending minute merged into 1h trend, got %d points", len(hourPts))
	}
}
