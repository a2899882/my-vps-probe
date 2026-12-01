package main

import (
	"database/sql"
	"my-vps-probe/common"
	"path/filepath"
	"testing"
	"time"
)

func notificationTestDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "test.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	old := db
	db = database
	for _, q := range []string{
		`CREATE TABLE ping_history(id INTEGER PRIMARY KEY,timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,server_id TEXT,target_name TEXT,delay REAL,loss_rate REAL)`,
		`CREATE TABLE notification_events(event_key TEXT PRIMARY KEY,sent_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE TABLE notification_log(id INTEGER PRIMARY KEY,created_at DATETIME DEFAULT CURRENT_TIMESTAMP,node_id TEXT,kind TEXT,status TEXT,message TEXT,error TEXT)`,
	} {
		if _, err := database.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	resetPingBuffers()
	invalidateCardPingCache()
	t.Cleanup(func() {
		db = old
		database.Close()
		resetPingBuffers()
		invalidateCardPingCache()
	})
	return database
}

func TestPingMinutesSurviveDelayedWritesAndTimezones(t *testing.T) {
	database := notificationTestDB(t)
	end := time.Date(2026, 9, 5, 13, 0, 30, 0, time.FixedZone("UTC+8", 8*3600))
	tasks := []common.PingTask{{Name: "TCP"}}
	for i := 59; i >= 0; i-- {
		recordPingSamples("n", []common.PingResult{{TargetName: "TCP", CurrentDelay: 12}}, end.Add(-time.Duration(i)*time.Minute))
	}
	st := common.ServerStatus{IsOnline: true, LastReport: end.Unix(), PingStatuses: []common.PingResult{{TargetName: "TCP", CurrentDelay: 12}}}
	before := cardPingStatuses("n", tasks, st, 3, end)
	if before[0].SampleMinutes != 60 || before[0].SuccessMinutes != 60 || before[0].History60[59] == nil || !before[0].HasCurrent {
		t.Fatalf("unflushed samples missing: %+v", before[0])
	}
	flushPingMinutes(end, false)
	var count int
	database.QueryRow(`SELECT COUNT(*) FROM ping_history`).Scan(&count)
	if count != 59 {
		t.Fatalf("closed minutes=%d, want 59", count)
	}
	points, err := readCardPingHistory(database, "n", end)
	if err != nil {
		t.Fatal(err)
	}
	after := cardPingStatuses("n", tasks, st, 3, end)
	if len(points) != 59 || after[0].SampleMinutes != 60 {
		t.Fatalf("cached/database samples not aligned: %d / %d", len(points), after[0].SampleMinutes)
	}
	for i, v := range after[0].History60 {
		if v == nil || *v != 12 {
			t.Fatalf("gap at %d", i)
		}
	}
	if after[0].HistoryStart != (end.Unix()/60-59)*60 {
		t.Fatal("window must use UTC epoch minutes")
	}
	// The same instant in UTC must produce an identical window.
	utc := buildCardPingStatuses("n", tasks, points, pendingPingMinutes(), st, 3, end.UTC())
	if utc[0].SampleMinutes != 60 || utc[0].HistoryStart != after[0].HistoryStart {
		t.Fatal("timezone changed sample coverage")
	}
}

func TestPingDatabaseFailureRetriesWithoutInventingData(t *testing.T) {
	database := notificationTestDB(t)
	now := time.Date(2026, 9, 5, 5, 10, 30, 0, time.UTC)
	recordPingSamples("n", []common.PingResult{{TargetName: "TCP", CurrentDelay: -1}}, now.Add(-time.Minute))
	recordPingSamples("n", []common.PingResult{{TargetName: "TCP", CurrentDelay: 20}}, now.Add(-time.Minute))
	database.Exec(`CREATE TRIGGER fail_write BEFORE INSERT ON ping_history BEGIN SELECT RAISE(FAIL,'test write failure'); END`)
	flushPingMinutes(now, false)
	if len(pendingPingMinutes()) != 1 {
		t.Fatal("failed write lost pending samples")
	}
	database.Exec(`DROP TRIGGER fail_write`)
	flushPingMinutes(now, false)
	if len(pendingPingMinutes()) != 0 {
		t.Fatal("successful retry did not clear buffer")
	}
	p := cardPingStatuses("n", []common.PingTask{{Name: "TCP"}}, common.ServerStatus{}, 3, now)[0]
	if p.SampleMinutes != 1 || p.SuccessMinutes != 0 || p.History60[58] == nil || *p.History60[58] != -1 || *p.HistoryLoss60[58] != 100 {
		t.Fatalf("first one-minute probe result was not preserved: %+v", p)
	}
	if p.History60[59] != nil || p.HasCurrent {
		t.Fatal("invented a live/healthy sample for an offline node")
	}
}

func TestPingKeepsExactlyOneResultPerTargetAndMinute(t *testing.T) {
	notificationTestDB(t)
	now := time.Date(2026, 9, 5, 5, 10, 30, 0, time.UTC)
	recordPingSamples("n", []common.PingResult{{TargetName: "TCP", CurrentDelay: 149}}, now)
	recordPingSamples("n", []common.PingResult{{TargetName: "TCP", CurrentDelay: 900}}, now.Add(20*time.Second))
	recordPingSamples("n", []common.PingResult{{TargetName: "TCP", CurrentDelay: -1}}, now.Add(29*time.Second))

	pending := pendingPingMinutes()
	if len(pending) != 1 {
		t.Fatalf("same minute created %d samples", len(pending))
	}
	for _, sample := range pending {
		delay, loss := sample.values()
		if sample.Count != 1 || sample.Success != 1 || delay != 149 || loss != 0 {
			t.Fatalf("minute changed after its first probe: %+v", sample)
		}
	}
}

func TestBatchCardHistoryPartitionsNodes(t *testing.T) {
	database := notificationTestDB(t)
	now := time.Date(2026, 9, 5, 5, 10, 30, 0, time.UTC)
	minute := now.Add(-time.Minute).UTC().Truncate(time.Minute).Format("2006-01-02 15:04:05")
	for _, row := range []struct {
		id    string
		delay float64
	}{{"node-a", 12}, {"node-b", 160}} {
		if _, err := database.Exec(`INSERT INTO ping_history(timestamp,server_id,target_name,delay,loss_rate) VALUES(?,?,?,?,0)`, minute, row.id, "TCP", row.delay); err != nil {
			t.Fatal(err)
		}
	}
	got, err := readAllCardPingHistory(database, []string{"node-a", "node-b", "missing"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got["node-a"]) != 1 || got["node-a"][0].Delay != 12 || len(got["node-b"]) != 1 || got["node-b"][0].Delay != 160 {
		t.Fatalf("batch history was not partitioned: %+v", got)
	}
	if len(got["missing"]) != 0 {
		t.Fatalf("missing node received history: %+v", got["missing"])
	}
}

func TestSubMinuteCardPingStatusesAndSampledAt(t *testing.T) {
	notificationTestDB(t)
	now := time.Date(2026, 12, 1, 21, 56, 45, 0, time.UTC)
	tasks := []common.PingTask{{Name: "深圳电信", IPVersion: "v4"}}

	samples := []struct {
		at    time.Time
		delay float64
	}{
		{time.Date(2026, 12, 1, 21, 56, 20, 0, time.UTC), 150},
		{time.Date(2026, 12, 1, 21, 56, 30, 0, time.UTC), -1},
		{time.Date(2026, 12, 1, 21, 56, 40, 0, time.UTC), 130},
	}
	for _, s := range samples {
		res := []common.PingResult{{TargetName: "深圳电信", IPVersion: "v4", CurrentDelay: s.delay, SampledAt: s.at.Unix()}}
		recordPingSamples("n1", res, s.at.Add(time.Second))
		recordPingSamples("n1", res, s.at.Add(4*time.Second))
	}

	pending := pendingPingMinutesForServer("n1")
	if len(pending) != 1 {
		t.Fatalf("expected 1 minute bucket, got %d", len(pending))
	}
	for _, v := range pending {
		delay, loss := v.values()
		if v.Count != 3 || v.Success != 2 || delay != 140 || loss < 33.3 || loss > 33.4 {
			t.Fatalf("unexpected minute aggregation: %+v delay=%v loss=%v", v, delay, loss)
		}
	}

	st := common.ServerStatus{
		IsOnline:   true,
		LastReport: now.Unix(),
		PingStatuses: []common.PingResult{{
			TargetName:   "深圳电信",
			IPVersion:    "v4",
			CurrentDelay: 130,
			SampledAt:    samples[2].at.Unix(),
		}},
	}
	cards := cardPingStatusesWithInterval("n1", tasks, st, 3, 10, now)
	if len(cards) != 1 {
		t.Fatalf("expected 1 card, got %d", len(cards))
	}
	c := cards[0]
	if c.IntervalSeconds != 10 {
		t.Fatalf("interval_seconds = %d, want 10", c.IntervalSeconds)
	}
	if c.CurrentAt != samples[2].at.Unix() {
		t.Fatalf("current_at = %d, want actual SampledAt %d (not LastReport %d)", c.CurrentAt, samples[2].at.Unix(), now.Unix())
	}
	// Card always uses 60-minute window: all 3 probes in 21:56 fold into slot 59 (avg 140ms, loss 33.33%)
	if c.SampleMinutes != 1 || c.SuccessMinutes != 1 {
		t.Fatalf("sample/success = %d/%d, want 1/1", c.SampleMinutes, c.SuccessMinutes)
	}
	if c.History60[59] == nil || *c.History60[59] != 140 {
		t.Fatalf("minute slot 59 = %v, want 140", c.History60[59])
	}
	if c.LossRate1H < 33.3 || c.LossRate1H > 33.4 {
		t.Fatalf("loss_rate_1h = %v, want ~33.33", c.LossRate1H)
	}
	if c.HistoryStart != (now.Unix()/60-59)*60 {
		t.Fatalf("history_start = %d, want %d", c.HistoryStart, (now.Unix()/60-59)*60)
	}
}
