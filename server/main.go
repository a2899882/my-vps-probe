package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/gorilla/websocket"
	"log"
	_ "modernc.org/sqlite"
	"my-vps-probe/common"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"
)

type AppConfig struct {
	SiteName             string                   `json:"site_name"`
	AdminUser            string                   `json:"admin_user"`
	AdminPass            string                   `json:"admin_pass"`
	Nodes                []common.NodeConfig      `json:"nodes"`
	GroupOrder           []string                 `json:"group_order,omitempty"`
	PingTasks            []common.PingTask        `json:"ping_tasks"`
	Ping                 common.PingConfig        `json:"ping"`
	ReturnRoute          common.ReturnRouteConfig `json:"return_route"`
	AgentAutoUpdate      *bool                    `json:"agent_auto_update,omitempty"`
	Telegram             TelegramConfig           `json:"telegram"`
	HistoryDays          int                      `json:"history_days"`
	PublicRefreshSeconds int                      `json:"public_refresh_seconds"`
	AgentReportSeconds   int                      `json:"agent_report_seconds"`
	PanelDomain          string                   `json:"panel_domain,omitempty"`
	BlockIPAccess        bool                     `json:"block_ip_access,omitempty"`
}

var (
	serverStatusMap   = make(map[string]common.ServerStatus)
	activeConns       = make(map[string]*agentConnection)
	connMutex         sync.Mutex
	appConfig         AppConfig
	configMutex       sync.RWMutex
	mapMutex          sync.RWMutex
	db                *sql.DB
	backgroundStop    = make(chan struct{})
	backgroundWorkers sync.WaitGroup
	connectionWorkers sync.WaitGroup
)

func basicAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		configMutex.RLock()
		expectedUser := appConfig.AdminUser
		expectedPass := appConfig.AdminPass
		configMutex.RUnlock()
		userOK := subtle.ConstantTimeCompare([]byte(user), []byte(expectedUser)) == 1
		passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(expectedPass)) == 1
		if !ok || !userOK || !passOK {
			w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func initDB() {
	var err error
	db, err = sql.Open("sqlite", "file:data.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-4000)")
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(1)
	for _, pragma := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA synchronous=NORMAL`,
		`PRAGMA busy_timeout=5000`,
		`PRAGMA foreign_keys=ON`,
		`PRAGMA temp_store=MEMORY`,
		`PRAGMA cache_size=-4000`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			log.Printf("database pragma failed: %v", err)
		}
	}

	mustExecDB(`CREATE TABLE IF NOT EXISTS ping_history (
id INTEGER PRIMARY KEY AUTOINCREMENT,
timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
server_id TEXT,
target_name TEXT,
delay REAL,
loss_rate REAL
);`)

	mustExecDB(`CREATE TABLE IF NOT EXISTS resource_history (
id INTEGER PRIMARY KEY AUTOINCREMENT,
timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
server_id TEXT,
cpu_usage REAL,
mem_used INTEGER,
mem_total INTEGER,
disk_used INTEGER,
disk_total INTEGER,
swap_used INTEGER,
swap_total INTEGER,
load_1 REAL,
net_in_speed INTEGER,
net_out_speed INTEGER,
tcp_connections INTEGER,
udp_connections INTEGER
);`)

	mustExecDB(`CREATE TABLE IF NOT EXISTS return_route_history (
id INTEGER PRIMARY KEY AUTOINCREMENT,
timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
server_id TEXT,
carrier TEXT,
label TEXT,
ip_version TEXT,
old_line TEXT,
new_line TEXT,
hops TEXT
);`)

	ensureResourceHistoryColumns()
	mustExecDB(`CREATE INDEX IF NOT EXISTS idx_ping_history_server_time
ON ping_history(server_id, timestamp);`)
	mustExecDB(`CREATE INDEX IF NOT EXISTS idx_resource_history_server_time
ON resource_history(server_id, timestamp);`)
	mustExecDB(`CREATE INDEX IF NOT EXISTS idx_return_route_history_server_time
ON return_route_history(server_id, timestamp);`)
	mustExecDB(`CREATE INDEX IF NOT EXISTS idx_ping_history_time
ON ping_history(timestamp);`)
	mustExecDB(`CREATE INDEX IF NOT EXISTS idx_resource_history_time
ON resource_history(timestamp);`)
	mustExecDB(`CREATE INDEX IF NOT EXISTS idx_return_route_history_time
ON return_route_history(timestamp);`)

	mustExecDB(`CREATE TABLE IF NOT EXISTS notification_events (
event_key TEXT PRIMARY KEY,
sent_at DATETIME DEFAULT CURRENT_TIMESTAMP,
sent_count INTEGER NOT NULL DEFAULT 1
);`)
	ensureNotificationColumns()

	mustExecDB(`CREATE TABLE IF NOT EXISTS notification_log (
 id INTEGER PRIMARY KEY AUTOINCREMENT, created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
 node_id TEXT, kind TEXT, status TEXT, message TEXT, error TEXT
);`)

	backgroundWorkers.Add(1)
	go func() {
		defer backgroundWorkers.Done()
		minuteTimer := time.NewTimer(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)))
		cleanupTicker := time.NewTicker(time.Hour)
		defer minuteTimer.Stop()
		defer cleanupTicker.Stop()
		for {
			select {
			case <-backgroundStop:
				return
			case tick := <-minuteTimer.C:
				saveHistoryToDB()
				flushPingMinutes(tick, false)
				flushMonthlyUsage()
				renewDueNodes(tick)
				minuteTimer.Reset(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)))
			case <-cleanupTicker.C:
				cleanupHistory()
			}
		}
	}()
}

func mustExecDB(query string, args ...interface{}) {
	if _, err := db.Exec(query, args...); err != nil {
		log.Fatalf("database init failed: %v", err)
	}
}

func cleanupHistory() {
	configMutex.RLock()
	days := appConfig.HistoryDays
	configMutex.RUnlock()
	if days < 1 || days > 365 {
		days = 7
	}
	cutoff := fmt.Sprintf("-%d days", days)
	if _, err := db.Exec("DELETE FROM ping_history WHERE timestamp <= datetime('now', ?)", cutoff); err != nil {
		log.Printf("cleanup ping history: %v", err)
	}
	if _, err := db.Exec("DELETE FROM resource_history WHERE timestamp <= datetime('now', ?)", cutoff); err != nil {
		log.Printf("cleanup resource history: %v", err)
	}
	routeCutoff := fmt.Sprintf("-%d days", max(days, 30))
	_, _ = db.Exec("DELETE FROM return_route_history WHERE timestamp <= datetime('now', ?)", routeCutoff)
	_, _ = db.Exec("DELETE FROM notification_events WHERE event_key LIKE 'expiry:%' AND sent_at <= datetime('now', '-7 days')")
	_, _ = db.Exec("DELETE FROM notification_log WHERE created_at < datetime('now', '-7 days') OR id NOT IN (SELECT id FROM notification_log ORDER BY id DESC LIMIT 1000)")
	_, _ = db.Exec("PRAGMA wal_checkpoint(PASSIVE)")
	_, _ = db.Exec("PRAGMA optimize")
}

func loadConfig() {
	data, err := os.ReadFile("config.json")
	isNew := err != nil
	if err == nil {
		if err := json.Unmarshal(data, &appConfig); err != nil {
			log.Fatalf("config.json 格式错误: %v", err)
		}
	} else {
		appConfig = AppConfig{
			SiteName: "探针看板", AdminUser: "admin", AdminPass: "123456",
			HistoryDays: 7, PublicRefreshSeconds: 3, AgentReportSeconds: 3,
			Nodes: []common.NodeConfig{{ID: "node-1", Name: "主控测试机", Token: "my_secret_token_123", ExpireDate: "2027/05/13", Region: "CN"}},
			PingTasks: []common.PingTask{
				{Name: "广东电信", Host: "gd-ct-v4.ip.zstaticcdn.com:80", IPVersion: "v4"},
				{Name: "广东联通", Host: "gd-cu-v4.ip.zstaticcdn.com:80", IPVersion: "v4"},
				{Name: "广东移动", Host: "gd-cm-v4.ip.zstaticcdn.com:80", IPVersion: "v4"},
			},
		}
	}
	if appConfig.AdminUser == "" {
		appConfig.AdminUser = "admin"
	}
	if appConfig.AdminPass == "" {
		appConfig.AdminPass = "123456"
	}
	if appConfig.SiteName == "" {
		appConfig.SiteName = "探针看板"
	}
	if isNew && len(appConfig.PingTasks) == 0 {
		appConfig.PingTasks = []common.PingTask{
			{Name: "广东电信", Host: "gd-ct-v4.ip.zstaticcdn.com:80", IPVersion: "v4"},
			{Name: "广东联通", Host: "gd-cu-v4.ip.zstaticcdn.com:80", IPVersion: "v4"},
			{Name: "广东移动", Host: "gd-cm-v4.ip.zstaticcdn.com:80", IPVersion: "v4"},
		}
	}
	normalizeAppConfig(&appConfig)
	appConfig.GroupOrder = normalizeGroupOrder(appConfig.GroupOrder, appConfig.Nodes)
	renewNodes(appConfig.Nodes, time.Now())
	if err := saveAppConfig(appConfig); err != nil {
		log.Fatalf("保存规范化配置失败: %v", err)
	}
}

func normalizeAppConfig(c *AppConfig) {
	if c.HistoryDays < 1 || c.HistoryDays > 365 {
		c.HistoryDays = 7
	}
	if c.PublicRefreshSeconds < 2 || c.PublicRefreshSeconds > 60 {
		c.PublicRefreshSeconds = 3
	}
	if c.AgentReportSeconds < 2 || c.AgentReportSeconds > 60 {
		c.AgentReportSeconds = 3
	}
	if c.Ping.EnableV4 == nil {
		v := true
		c.Ping.EnableV4 = &v
	}
	if c.Ping.EnableV6 == nil {
		v := true
		c.Ping.EnableV6 = &v
	}
	c.Ping.IntervalSeconds = common.NormalizePingInterval(c.Ping.IntervalSeconds)
	for i := range c.PingTasks {
		c.PingTasks[i].IPVersion = common.NormalizeIPVersion(c.PingTasks[i].IPVersion)
		if c.PingTasks[i].Enabled == nil {
			v := true
			c.PingTasks[i].Enabled = &v
		}
	}
	if c.AgentAutoUpdate == nil {
		v := true
		c.AgentAutoUpdate = &v
	}
	normalizeReturnRouteConfig(&c.ReturnRoute)
	c.Telegram.normalize()
}

var upgrader = websocket.Upgrader{
	HandshakeTimeout: 10 * time.Second,
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		u, err := url.Parse(origin)
		return err == nil && strings.EqualFold(u.Host, r.Host)
	},
}

func pingTasksForNode(tasks []common.PingTask, nodeID string) []common.PingTask {
	out := make([]common.PingTask, 0, len(tasks))
	for _, t := range tasks {
		if t.NodeIDs == nil {
			out = append(out, t)
			continue
		}
		for _, id := range t.NodeIDs {
			if id == nodeID {
				out = append(out, t)
				break
			}
		}
	}
	return out
}

func activePingTasksForNode(tasks []common.PingTask, pingCfg common.PingConfig, nodeID string) []common.PingTask {
	enableV4 := common.BoolEnabled(pingCfg.EnableV4)
	enableV6 := common.BoolEnabled(pingCfg.EnableV6)
	assigned := pingTasksForNode(tasks, nodeID)
	out := make([]common.PingTask, 0, len(assigned))
	for _, t := range assigned {
		if !common.BoolEnabled(t.Enabled) {
			continue
		}
		ver := common.NormalizeIPVersion(t.IPVersion)
		if ver == "v4" && !enableV4 {
			continue
		}
		if ver == "v6" && !enableV6 {
			continue
		}
		t.IPVersion = ver
		out = append(out, t)
	}
	return out
}

func tuneLowMemoryRuntime() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(75)
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(64 << 20)
	}
}

func main() {
	tuneLowMemoryRuntime()
	loadConfig()
	initDB()
	startNotificationWorker()
	defer db.Close()
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		http.ServeFile(w, r, "server/index.html")
	})
	http.HandleFunc("/admin", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		http.ServeFile(w, r, "server/admin.html")
	})
	http.HandleFunc("/probe-agent-amd64", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		http.ServeFile(w, r, "server/probe-agent-amd64")
	})
	http.HandleFunc("/probe-agent-arm64", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		http.ServeFile(w, r, "server/probe-agent-arm64")
	})
	http.HandleFunc("/install.sh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		http.ServeFile(w, r, "install.sh")
	})
	http.HandleFunc("/download/agent.go", func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, "agent/main.go") })
	http.HandleFunc("/api/admin/traffic", basicAuth(trafficCalibrationHandler))
	http.HandleFunc("/api/admin/backup", basicAuth(backupExportHandler))
	http.HandleFunc("/api/admin/restore", basicAuth(backupRestoreHandler))
	http.HandleFunc("/api/admin/local-op", func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackAddr(r.RemoteAddr) || r.Header.Get("X-Probe-Local") != "1" {
			writeAPIError(w, http.StatusForbidden, "Forbidden")
			return
		}
		if r.Method == http.MethodGet {
			configMutex.RLock()
			resp := map[string]interface{}{
				"panel_domain":    appConfig.PanelDomain,
				"block_ip_access": appConfig.BlockIPAccess,
				"nodes":           len(appConfig.Nodes),
			}
			configMutex.RUnlock()
			writeJSON(w, http.StatusOK, resp)
			return
		}
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "Method Not Allowed")
			return
		}
		var req struct {
			PanelDomain   *string `json:"panel_domain"`
			BlockIPAccess *bool   `json:"block_ip_access"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
		configMutex.Lock()
		next := appConfig
		next.Nodes = append([]common.NodeConfig(nil), appConfig.Nodes...)
		next.GroupOrder = append([]string(nil), appConfig.GroupOrder...)
		next.PingTasks = append([]common.PingTask(nil), appConfig.PingTasks...)
		if req.PanelDomain != nil {
			next.PanelDomain = strings.ToLower(trimLimited(*req.PanelDomain, 255))
		}
		if req.BlockIPAccess != nil {
			next.BlockIPAccess = *req.BlockIPAccess
		}
		if err := saveAppConfig(next); err != nil {
			configMutex.Unlock()
			writeAPIError(w, http.StatusInternalServerError, err.Error())
			return
		}
		appConfig = next
		configMutex.Unlock()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status":          "ok",
			"panel_domain":    next.PanelDomain,
			"block_ip_access": next.BlockIPAccess,
		})
	})
	http.HandleFunc("/api/admin/config", basicAuth(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			configMutex.RLock()
			safeConfig := appConfig
			safeConfig.Nodes = append([]common.NodeConfig(nil), appConfig.Nodes...)
			safeConfig.GroupOrder = append([]string(nil), appConfig.GroupOrder...)
			safeConfig.PingTasks = append([]common.PingTask(nil), appConfig.PingTasks...)
			safeConfig.ReturnRoute.Targets = append([]common.ReturnRouteTarget(nil), appConfig.ReturnRoute.Targets...)
			if appConfig.ReturnRoute.NodeIDs != nil {
				safeConfig.ReturnRoute.NodeIDs = append([]string(nil), appConfig.ReturnRoute.NodeIDs...)
			}
			safeConfig.AdminPass = ""
			safeConfig.Telegram.Token = ""
			configMutex.RUnlock()
			writeJSON(w, http.StatusOK, safeConfig)
		case http.MethodPost:
			r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
			var newConfig AppConfig
			if err := json.NewDecoder(r.Body).Decode(&newConfig); err != nil {
				writeAPIError(w, http.StatusBadRequest, "配置格式无效："+err.Error())
				return
			}

			configMutex.Lock()
			if newConfig.AdminPass == "" {
				newConfig.AdminPass = appConfig.AdminPass
			}
			if newConfig.Telegram.Token == "" {
				newConfig.Telegram.Token = appConfig.Telegram.Token
			}
			if newConfig.PanelDomain == "" && appConfig.PanelDomain != "" {
				newConfig.PanelDomain = appConfig.PanelDomain
			}
			if !newConfig.BlockIPAccess && appConfig.BlockIPAccess {
				newConfig.BlockIPAccess = appConfig.BlockIPAccess
			}
			if err := validateConfig(&newConfig); err != nil {
				configMutex.Unlock()
				writeAPIError(w, http.StatusBadRequest, err.Error())
				return
			}
			oldRR := appConfig.ReturnRoute
			renewNodes(newConfig.Nodes, time.Now())
			if err := saveAppConfig(newConfig); err != nil {
				configMutex.Unlock()
				log.Printf("save config: %v", err)
				writeAPIError(w, http.StatusInternalServerError, "配置写入失败")
				return
			}
			appConfig = newConfig
			configMutex.Unlock()
			routeMonitor.resetOnConfigChange(oldRR, newConfig.ReturnRoute)

			hotPushAllAgents()
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		default:
			w.Header().Set("Allow", "GET, POST")
			writeAPIError(w, http.StatusMethodNotAllowed, "Method Not Allowed")
		}
	}))
	http.HandleFunc("/api/admin/runtime", basicAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, "Method Not Allowed")
			return
		}
		writeJSON(w, http.StatusOK, adminRuntimeSnapshot())
	}))
	http.HandleFunc("/api/admin/notifications", basicAuth(notificationLogHandler))
	http.HandleFunc("/api/admin/agents/update", basicAuth(adminTriggerAgentUpdateHandler))
	http.HandleFunc("/api/admin/telegram/test", basicAuth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		configMutex.RLock()
		tg := appConfig.Telegram
		configMutex.RUnlock()
		if !tg.Enabled || tg.Token == "" || tg.ChatID == "" {
			http.Error(w, "请先启用 TG 通知，并填写 Bot Token 与 Chat ID 后保存", http.StatusBadRequest)
			return
		}
		testMessage := "✅ My VPS Probe 测试通知\nTG 通知配置成功。"
		sendErr := sendTelegram(tg, testMessage)
		recordNotificationDelivery([]notification{{Kind: "test", Message: testMessage}}, sendErr, time.Now())
		if sendErr != nil {
			http.Error(w, sendErr.Error(), http.StatusBadGateway)
			return
		}
		w.Write([]byte(`{"status":"ok"}`))
	}))

	http.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		token := r.URL.Query().Get("token")
		configMutex.RLock()
		var cNode common.NodeConfig
		found := false
		for _, n := range appConfig.Nodes {
			if n.Token == token {
				cNode = n
				found = true
				break
			}
		}
		pTasks := append([]common.PingTask(nil), appConfig.PingTasks...)
		pingCfg := appConfig.Ping
		rrCfg := appConfig.ReturnRoute
		reportSeconds := appConfig.AgentReportSeconds
		configMutex.RUnlock()
		if !found {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		rawConn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		connectionWorkers.Add(1)
		defer connectionWorkers.Done()
		conn := &agentConnection{conn: rawConn}
		defer conn.close()
		connMutex.Lock()
		if old := activeConns[cNode.ID]; old != nil && old != conn {
			_ = old.close()
		}
		activeConns[cNode.ID] = conn
		connMutex.Unlock()
		defer func() {
			connMutex.Lock()
			if activeConns[cNode.ID] == conn {
				delete(activeConns, cNode.ID)
				markNodeOffline(cNode.ID)
			}
			connMutex.Unlock()
		}()
		writeErr := conn.writeJSON(common.AgentInstruction{
			ServerName:    cNode.Name,
			PingTasks:     activePingTasksForNode(pTasks, pingCfg, cNode.ID),
			PingConfig:    pingCfg,
			ReturnRoute:   returnRouteForNode(rrCfg, cNode.ID),
			ReportSeconds: reportSeconds,
		})
		if writeErr != nil {
			return
		}
		mapMutex.Lock()
		st := serverStatusMap[cNode.ID]
		st.IsOnline = true
		serverStatusMap[cNode.ID] = st
		mapMutex.Unlock()
		conn.conn.SetReadLimit(2 << 20)
		for {
			var next common.ServerStatus
			_ = conn.conn.SetReadDeadline(time.Now().Add(reportFreshness(reportSeconds)))
			if err := conn.conn.ReadJSON(&next); err != nil {
				connMutex.Lock()
				isCurrent := activeConns[cNode.ID] == conn
				connMutex.Unlock()
				if isCurrent {
					markNodeOffline(cNode.ID)
				}
				break
			}
			now := time.Now()
			next, corrected := sanitizeReportedStatus(next, st)
			logStatusCorrections(cNode.ID, corrected, now)
			configMutex.RLock()
			currentNode, valid := configuredNode(appConfig.Nodes, cNode.ID, token)
			tg := appConfig.Telegram
			reportSeconds = appConfig.AgentReportSeconds
			nodeTasks := activePingTasksForNode(appConfig.PingTasks, appConfig.Ping, cNode.ID)
			currentPingCfg := appConfig.Ping
			currentRR := appConfig.ReturnRoute
			autoUpdate := common.BoolEnabled(appConfig.AgentAutoUpdate)
			if !valid {
				configMutex.RUnlock()
				break
			}
			connMutex.Lock()
			if activeConns[cNode.ID] != conn {
				connMutex.Unlock()
				configMutex.RUnlock()
				break
			}
			st = next
			st.ServerID = cNode.ID
			st.IsOnline = true
			st.LastReport = now.Unix()
			observeMonthlyUsage(currentNode.ID, currentNode.ExpireDate, st, now)
			mapMutex.Lock()
			serverStatusMap[cNode.ID] = st
			mapMutex.Unlock()
			connMutex.Unlock()
			configMutex.RUnlock()
			recordPingSamples(cNode.ID, st.PingStatuses, now)
			resourceMonitor.observe(currentNode, st, tg, reportSeconds, now)
			tcpBlockMonitor.observe(currentNode, nodeTasks, st, tg, reportSeconds, now)
			routeMonitor.observe(currentNode, st.ReturnRoutes, currentRR, now)
			maybePushAgentAutoUpdate(currentNode.ID, currentNode.Name, conn, st, nodeTasks, currentPingCfg, returnRouteForNode(currentRR, currentNode.ID), reportSeconds, autoUpdate)
		}
	})
	http.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		configMutex.RLock()
		nodeConfigs := append([]common.NodeConfig(nil), appConfig.Nodes...)
		groupOrder := append([]string(nil), appConfig.GroupOrder...)
		pingTasks := append([]common.PingTask(nil), appConfig.PingTasks...)
		pingCfg := appConfig.Ping
		rrCfg := appConfig.ReturnRoute
		siteName := appConfig.SiteName
		refreshSeconds := appConfig.PublicRefreshSeconds
		reportSeconds := appConfig.AgentReportSeconds
		configMutex.RUnlock()
		mapMutex.RLock()
		statuses := make(map[string]common.ServerStatus, len(serverStatusMap))
		for id, status := range serverStatusMap {
			statuses[id] = status
		}
		mapMutex.RUnlock()

		now := time.Now()
		cardNodeIDs := make([]string, 0, len(nodeConfigs))
		for _, node := range nodeConfigs {
			cardNodeIDs = append(cardNodeIDs, node.ID)
		}
		pingInterval := common.NormalizePingInterval(pingCfg.IntervalSeconds)
		primeCardPingHistory(cardNodeIDs, now)
		nodes := make([]FrontendNode, 0, len(nodeConfigs))
		for _, n := range nodeConfigs {
			st := statuses[n.ID]
			st.IsOnline = statusIsFresh(st, reportSeconds, now)
			nodeTasks := activePingTasksForNode(pingTasks, pingCfg, n.ID)
			st.CardPingStatuses = cardPingStatusesWithInterval(n.ID, nodeTasks, st, reportSeconds, pingInterval, now)
			if rrCfg.Enabled && returnRouteAllowsNode(rrCfg, n.ID) {
				st.ReturnRoutes = routeMonitor.enrich(n.ID, st.ReturnRoutes)
			} else {
				st.ReturnRoutes = nil
			}
			fn := buildFrontendNode(n, st)
			fn.TCPBlocked = isNodeTCPBlocked(n.ID, nodeTasks, st, reportSeconds, now)
			nodes = append(nodes, fn)
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"site_name": siteName, "nodes": nodes, "group_order": groupOrder, "ping_tasks": pingTasks,
			"ping_config": pingCfg, "return_route_config": map[string]interface{}{
				"enabled":          rrCfg.Enabled,
				"interval_minutes": rrCfg.IntervalMinutes,
			},
			"refresh_seconds": refreshSeconds, "updated_at": now.Unix(),
		})
	})
	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.Ping(); err != nil {
			writeAPIError(w, http.StatusServiceUnavailable, "database unavailable")
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok", "resource_history": resourceHistorySnapshot()})
	})
	http.HandleFunc("/api/ping_history", trendHistoryHandler("ping"))
	http.HandleFunc("/api/resource_history", trendHistoryHandler("resource"))
	http.HandleFunc("/api/return_route_history", returnRouteHistoryHandler)
	http.HandleFunc("/api/admin/return_route_history/clear", basicAuth(returnRouteHistoryClearHandler))
	fmt.Println("🚀 My VPS Probe 已启动，监听 :8080")
	server := &http.Server{
		Addr:              ":8080",
		Handler:           securityHeaders(ipAccessGuard(gzipTextResponses(http.DefaultServeMux))),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case sig := <-stop:
		log.Printf("received %s, shutting down", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		close(backgroundStop)
		backgroundWorkers.Wait()
		connMutex.Lock()
		for _, conn := range activeConns {
			_ = conn.close()
		}
		connMutex.Unlock()
		connectionWorkers.Wait()
		flushPingMinutes(time.Now(), true)
		flushMonthlyUsage()
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}
}
