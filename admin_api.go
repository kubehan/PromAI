package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"PromAI/pkg/alerting/notifier"
	"PromAI/pkg/config"
	"PromAI/pkg/database"
	"PromAI/pkg/metrics"
	"PromAI/pkg/notify"
	piagent "PromAI/pkg/pi-agent"
	"PromAI/pkg/prometheus"
	"PromAI/pkg/report"

	"github.com/prometheus/common/model"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
)

type InspectTask struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"` // running, completed, failed
	Message   string    `json:"message"`
	ReportURL string    `json:"report_url,omitempty"`
	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

var (
	inspectTasks   = make(map[string]*InspectTask)
	inspectTasksMu sync.RWMutex
	taskCounter    int64
)

func newTaskID() string {
	return fmt.Sprintf("task_%d_%d", time.Now().Unix(), atomic.AddInt64(&taskCounter, 1))
}

type MetricHealthData struct {
	MetricName    string            `json:"metric_name"`
	TypeName      string            `json:"type_name"`
	Status        string            `json:"status"`
	Value         float64           `json:"value"`
	Unit          string            `json:"unit"`
	Threshold     float64           `json:"threshold"`
	ThresholdType string            `json:"threshold_type"`
	Labels        map[string]string `json:"labels"`
}

type DatasourceHealthSnapshot struct {
	DatasourceName string             `json:"datasource_name"`
	TotalMetrics   int                `json:"total_metrics"`
	CriticalCount  int                `json:"critical_count"`
	WarningCount   int                `json:"warning_count"`
	Metrics        []MetricHealthData `json:"metrics"`
}

func reportDataToHealth(data *report.ReportData) *DatasourceHealthSnapshot {
	var metrics []MetricHealthData
	criticals := 0
	warnings := 0
	for _, group := range data.MetricGroups {
		for metricName, metricList := range group.MetricsByName {
			for _, m := range metricList {
				if m.Status == "critical" {
					criticals++
				} else if m.Status == "warning" {
					warnings++
				}
				labels := make(map[string]string)
				for _, l := range m.Labels {
					key := l.Alias
					if key == "" {
						key = l.Name
					}
					labels[key] = l.Value
				}
				metrics = append(metrics, MetricHealthData{
					MetricName:    metricName,
					TypeName:      group.Type,
					Status:        m.Status,
					Value:         m.Value,
					Unit:          m.Unit,
					Threshold:     m.Threshold,
					ThresholdType: m.ThresholdType,
					Labels:        labels,
				})
			}
		}
	}
	return &DatasourceHealthSnapshot{
		DatasourceName: data.Datasource,
		TotalMetrics:   len(metrics),
		CriticalCount:  criticals,
		WarningCount:   warnings,
		Metrics:        metrics,
	}
}

func buildHealthSnapshot(data *report.ReportData) string {
	var metrics []MetricHealthData
	for _, group := range data.MetricGroups {
		for metricName, metricList := range group.MetricsByName {
			for _, m := range metricList {
				labels := make(map[string]string)
				for _, l := range m.Labels {
					key := l.Alias
					if key == "" {
						key = l.Name
					}
					labels[key] = l.Value
				}
				metrics = append(metrics, MetricHealthData{
					MetricName:    metricName,
					TypeName:      group.Type,
					Status:        m.Status,
					Value:         m.Value,
					Unit:          m.Unit,
					Threshold:     m.Threshold,
					ThresholdType: m.ThresholdType,
					Labels:        labels,
				})
			}
		}
	}
	snapshot := DatasourceHealthSnapshot{
		DatasourceName: data.Datasource,
		TotalMetrics:   len(metrics),
		Metrics:        metrics,
	}
	for _, m := range metrics {
		if m.Status == "critical" {
			snapshot.CriticalCount++
		} else if m.Status == "warning" {
			snapshot.WarningCount++
		}
	}
	b, _ := json.Marshal(snapshot)
	return string(b)
}

var (
	latestReports   map[string]*DatasourceHealthSnapshot
	latestReportsMu sync.RWMutex
	healthCache     map[string]interface{}
	healthCacheMu   sync.RWMutex
)

func setLatestReport(key string, data *DatasourceHealthSnapshot) {
	latestReportsMu.Lock()
	defer latestReportsMu.Unlock()
	if latestReports == nil {
		latestReports = make(map[string]*DatasourceHealthSnapshot)
	}
	latestReports[key] = data
	invalidateHealthCache()
}

func getLatestReport(key string) *DatasourceHealthSnapshot {
	latestReportsMu.RLock()
	defer latestReportsMu.RUnlock()
	if latestReports == nil {
		return nil
	}
	return latestReports[key]
}

func invalidateHealthCache() {
	healthCacheMu.Lock()
	defer healthCacheMu.Unlock()
	healthCache = nil
}

func getHealthCache(dsID string) (map[string]interface{}, bool) {
	healthCacheMu.RLock()
	defer healthCacheMu.RUnlock()
	if healthCache == nil {
		return nil, false
	}
	key := dsID
	if v, ok := healthCache[key]; ok {
		if data, ok := v.(map[string]interface{}); ok {
			return data, true
		}
	}
	return nil, false
}

func setHealthCache(dsID string, data map[string]interface{}) {
	healthCacheMu.Lock()
	defer healthCacheMu.Unlock()
	if healthCache == nil {
		healthCache = make(map[string]interface{})
	}
	healthCache[dsID] = data
}

func loadLatestReports() {
	var records []database.ReportRecord
	database.DB.Where("metrics_json != ''").Order("created_at desc").Find(&records)
	seen := make(map[string]bool)
	for _, r := range records {
		key := r.DatasourceName
		if seen[key] {
			continue
		}
		seen[key] = true
		var snapshot DatasourceHealthSnapshot
		if err := json.Unmarshal([]byte(r.MetricsJSON), &snapshot); err == nil {
			setLatestReport(key, &snapshot)
		}
	}
	log.Printf("已加载 %d 个数据源的最新巡检快照", len(seen))
}

func populateDatasourceHealthFields(datasources []database.DataSource) {
	if len(datasources) == 0 {
		return
	}
	urls := make([]string, 0, len(datasources))
	for _, ds := range datasources {
		if ds.URL != "" {
			urls = append(urls, ds.URL)
		}
	}

	reportMap := make(map[string]database.ReportRecord, len(datasources))
	if len(urls) > 0 {
		var latestRecords []database.ReportRecord
		database.DB.Where("datasource_name IN ?", urls).Order("created_at desc").Find(&latestRecords)
		for _, r := range latestRecords {
			if _, ok := reportMap[r.DatasourceName]; !ok {
				reportMap[r.DatasourceName] = r
			}
		}
	}

	for i := range datasources {
		ds := &datasources[i]
		if getLatestReport(ds.URL) != nil {
			ds.ReportStatus = "online"
		} else {
			ds.ReportStatus = "unknown"
		}
		if rec, ok := reportMap[ds.URL]; ok && rec.ID > 0 {
			t := rec.CreatedAt
			ds.LastReportAt = &t
		}
		if ds.ConnectionStatus == "" {
			ds.ConnectionStatus = "unknown"
		}
		if ds.ReportStatus == "online" || ds.ConnectionStatus == "online" {
			ds.HealthStatus = "online"
		} else {
			ds.HealthStatus = "unknown"
		}
	}
}

type AdminAPI struct {
	collector      *metrics.Collector
	config         *config.Config
	authUser       string
	authPass       string
	jwtSecret      string
	db             *gorm.DB
	syncCronJobs   map[uint]cron.EntryID
	syncCronJobsMu sync.Mutex
}

func NewAdminAPI(collector *metrics.Collector, cfg *config.Config, db *gorm.DB) *AdminAPI {
	authUser := cfg.Auth.Username
	authPass := cfg.Auth.Password
	jwtSecret := cfg.Auth.JWTSecret

	if envUser := os.Getenv("PROMAI_AUTH_USERNAME"); envUser != "" {
		authUser = envUser
	}
	if envPass := os.Getenv("PROMAI_AUTH_PASSWORD"); envPass != "" {
		authPass = envPass
	}

	if authUser == "" {
		authUser = "admin"
	}
	if authPass == "" {
		authPass = "admin"
	}
	if err := validateJWTSecret(jwtSecret); err != nil {
		log.Printf("[Auth] JWT 签名密钥配置无效，认证接口将拒绝服务: %v", err)
		jwtSecret = ""
	}

	return &AdminAPI{
		collector:    collector,
		config:       cfg,
		authUser:     authUser,
		authPass:     authPass,
		jwtSecret:    jwtSecret,
		db:           db,
		syncCronJobs: make(map[uint]cron.EntryID),
	}
}

func (a *AdminAPI) RegisterHandlers(mux *http.ServeMux) {
	logged := a.logRequest

	// Public auth routes (no auth required)
	mux.HandleFunc("/api/promai/auth/login", logged(a.handleLogin))

	// Auth middleware helper
	auth := a.authMiddleware

	// Protected routes
	mux.HandleFunc("/api/promai/auth/me", logged(auth(a.handleMe)))
	mux.HandleFunc("/api/promai/datasources", logged(auth(a.handleDataSources)))
	mux.HandleFunc("/api/promai/datasources/all", logged(auth(a.handleAllDataSources)))
	mux.HandleFunc("/api/promai/datasources/", logged(auth(a.handleDataSourceByID)))
	mux.HandleFunc("/api/promai/datasources/import", logged(auth(a.handleImportDatasource)))
	mux.HandleFunc("/api/promai/datasources/apply-template", logged(auth(a.handleApplyTemplate)))
	mux.HandleFunc("/api/promai/notifications", logged(auth(a.handleNotifications)))
	mux.HandleFunc("/api/promai/notifications/all", logged(auth(a.handleAllNotifications)))
	mux.HandleFunc("/api/promai/notifications/", logged(auth(a.handleNotificationByID)))
	mux.HandleFunc("/api/promai/notifications/test", logged(auth(a.handleTestNotification)))
	mux.HandleFunc("/api/promai/notifications/template/preview", logged(auth(a.handleTemplatePreview)))
	mux.HandleFunc("/api/promai/cronjobs", logged(auth(a.handleCronJobs)))
	mux.HandleFunc("/api/promai/cronjobs/", logged(auth(a.handleCronJobByID)))
	mux.HandleFunc("/api/promai/report-records", logged(auth(a.handleReports)))
	mux.HandleFunc("/api/promai/report-records/", logged(auth(a.handleReportByID)))
	mux.HandleFunc("/api/promai/metrics/types", logged(auth(a.handleMetricTypes)))
	mux.HandleFunc("/api/promai/metrics/types/", logged(auth(a.handleMetricTypeByID)))
	mux.HandleFunc("/api/promai/metrics/configs", logged(auth(a.handleMetricConfigs)))
	mux.HandleFunc("/api/promai/metrics/configs/", logged(auth(a.handleMetricConfigByID)))
	mux.HandleFunc("/api/promai/metrics/validate", logged(auth(a.handleValidatePromQL)))
	mux.HandleFunc("/api/promai/templates", logged(auth(a.handleTemplates)))
	mux.HandleFunc("/api/promai/templates/all", logged(auth(a.handleAllTemplates)))
	mux.HandleFunc("/api/promai/templates/init", logged(auth(a.handleInitTemplates)))
	mux.HandleFunc("/api/promai/templates/", logged(auth(a.handleTemplateByID)))
	mux.HandleFunc("/api/promai/settings", logged(auth(a.handleSettings)))
	mux.HandleFunc("/api/promai/inspect", logged(auth(a.handleInspect)))
	mux.HandleFunc("/api/promai/inspect/records", logged(auth(a.handleInspectRecords)))
	mux.HandleFunc("/api/promai/inspect/task/", logged(auth(a.handleInspectTask)))
	mux.HandleFunc("/api/promai/ai/skills/manifest", logged(auth(a.handleAISkillManifest)))
	mux.HandleFunc("/api/promai/ai/skills/stats/trend", logged(auth(a.handleAISkillTrend)))
	mux.HandleFunc("/api/promai/ai/skills/stats", logged(auth(a.handleAISkillStats)))
	mux.HandleFunc("/api/promai/ai/skills", logged(auth(a.handleAISkills)))
	mux.HandleFunc("/api/promai/ai/skills/", logged(auth(a.handleAISkillByName)))
	log.Printf("[AdminAPI] Skills 路由已注册: manifest/stats/skills/skills/")
	mux.HandleFunc("/api/promai/dashboard/stats", logged(auth(a.handleDashboardStats)))
	mux.HandleFunc("/api/promai/dashboard/health", logged(auth(a.handleDashboardHealth)))
	mux.HandleFunc("/api/promai/dashboard/health/trend", logged(auth(a.handleDashboardHealthTrend)))
	mux.HandleFunc("/api/promai/sync-sources", logged(auth(a.handleSyncSources)))
	mux.HandleFunc("/api/promai/sync-sources/", logged(auth(a.handleSyncSourceByID)))

	// ===== Alerting 子系统 =========================================================
	mux.HandleFunc("/api/promai/alert/rules", logged(auth(a.handleAlertRules)))
	mux.HandleFunc("/api/promai/alert/rules/", logged(auth(a.handleAlertRuleByID)))
	mux.HandleFunc("/api/promai/alert/silences", logged(auth(a.handleAlertSilences)))
	mux.HandleFunc("/api/promai/alert/silences/", logged(auth(a.handleAlertSilenceByID)))
	mux.HandleFunc("/api/promai/alert/inhibits", logged(auth(a.handleAlertInhibits)))
	mux.HandleFunc("/api/promai/alert/inhibits/", logged(auth(a.handleAlertInhibitByID)))
	mux.HandleFunc("/api/promai/alert/routes", logged(auth(a.handleAlertRoutes)))
	mux.HandleFunc("/api/promai/alert/routes/", logged(auth(a.handleAlertRouteByID)))
	mux.HandleFunc("/api/promai/alert/instances", logged(auth(a.handleAlertInstances)))
	mux.HandleFunc("/api/promai/alert/instances/trend", logged(auth(a.handleAlertInstancesTrend)))
	mux.HandleFunc("/api/promai/alert/instances/", logged(auth(a.handleAlertInstanceByFP)))
	mux.HandleFunc("/api/promai/alert/history/timeline", logged(auth(a.handleAlertHistoryTimeline)))
	mux.HandleFunc("/api/promai/alert/history", logged(auth(a.handleAlertHistory)))
	mux.HandleFunc("/api/promai/alert/groups", logged(auth(a.handleAlertGroups)))
	mux.HandleFunc("/api/promai/alert/notify-logs", logged(auth(a.handleAlertNotifyLogs)))
	mux.HandleFunc("/api/promai/alert/stats", logged(auth(a.handleAlertStats)))
	mux.HandleFunc("/api/promai/alert/evaluator/status", logged(auth(a.handleAlertEvaluatorStatus)))

	log.Printf("[AdminAPI] 管理接口已注册")
}

// authMiddleware 验证 JWT Token
func (a *AdminAPI) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.jwtSecret == "" {
			log.Printf("[Auth] JWT 签名密钥未配置，拒绝认证请求")
			writeError(w, 500, "服务端认证配置错误")
			return
		}
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			log.Printf("[Auth] Token 缺失: %s %s", r.Method, r.URL.Path)
			writeError(w, 401, "未登录")
			return
		}
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || parts[0] != "Bearer" {
			log.Printf("[Auth] Token 格式错误: %s %s", r.Method, r.URL.Path)
			writeError(w, 401, "无效的认证令牌")
			return
		}
		claims, err := validateToken(parts[1], a.jwtSecret)
		if err != nil {
			log.Printf("[Auth] Token 校验失败: %v", err)
			writeError(w, 401, "认证令牌无效或已过期")
			return
		}
		ctx := context.WithValue(r.Context(), "username", claims.Username)
		next(w, r.WithContext(ctx))
	}
}

// handleLogin 处理登录请求
func (a *AdminAPI) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "请求体格式错误")
		return
	}
	if req.Username == "" || req.Password == "" {
		writeError(w, 400, "用户名和密码不能为空")
		return
	}
	if req.Username != a.authUser || req.Password != a.authPass {
		log.Printf("[Auth] 登录失败: %s (密码错误)", req.Username)
		writeError(w, 401, "用户名或密码错误")
		return
	}
	if a.jwtSecret == "" {
		log.Printf("[Auth] JWT 签名密钥未配置，拒绝生成令牌")
		writeError(w, 500, "服务端认证配置错误")
		return
	}
	token, err := generateToken(req.Username, a.jwtSecret)
	if err != nil {
		log.Printf("[Auth] 生成令牌失败: %v", err)
		writeError(w, 500, "生成令牌失败")
		return
	}
	log.Printf("[Auth] 登录成功: %s", req.Username)
	writeJSON(w, map[string]interface{}{
		"token":    token,
		"username": req.Username,
	})
}

// handleMe 返回当前登录用户信息
func (a *AdminAPI) handleMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	username, _ := r.Context().Value("username").(string)
	writeJSON(w, map[string]interface{}{
		"username": username,
	})
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func getLastPathID(path string) (uint, error) {
	parts := strings.Split(strings.TrimRight(path, "/"), "/")
	if len(parts) == 0 {
		return 0, fmt.Errorf("no path segments")
	}
	idStr := parts[len(parts)-1]
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid id: %s", idStr)
	}
	return uint(id), nil
}

func parseParentID(path string) (uint, error) {
	parts := strings.Split(strings.TrimRight(path, "/"), "/")
	if len(parts) < 2 {
		return 0, fmt.Errorf("no parent id")
	}
	idStr := parts[len(parts)-2]
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid parent id: %s", idStr)
	}
	return uint(id), nil
}

func maskPassword(ds []database.DataSource) {
	for i := range ds {
		ds[i].Password = ""
	}
}

// loggingResponseWriter 捕获状态码用于请求日志
type loggingResponseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (lrw *loggingResponseWriter) WriteHeader(code int) {
	lrw.statusCode = code
	lrw.ResponseWriter.WriteHeader(code)
}

// Hijack 透传底层连接，WebSocket 升级依赖该接口。
func (lrw *loggingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := lrw.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("底层 ResponseWriter 不支持 Hijack")
	}
	return hijacker.Hijack()
}

func (lrw *loggingResponseWriter) Flush() {
	if flusher, ok := lrw.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (a *AdminAPI) logRequest(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		lrw := &loggingResponseWriter{ResponseWriter: w, statusCode: 200}
		next(lrw, r)
		dur := time.Since(start)
		if dur > time.Second {
			log.Printf("[API] %s %s %d %v", r.Method, r.URL.Path, lrw.statusCode, dur)
		} else {
			log.Printf("[API] %s %s %d %dms", r.Method, r.URL.Path, lrw.statusCode, dur.Milliseconds())
		}
	}
}

func (a *AdminAPI) handleDataSources(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		if page < 1 {
			page = 1
		}
		if pageSize < 1 || pageSize > 200 {
			pageSize = 50
		}

		query := database.DB.Model(&database.DataSource{})
		if kw := r.URL.Query().Get("keyword"); kw != "" {
			query = query.Where("name LIKE ? OR url LIKE ?", "%"+kw+"%", "%"+kw+"%")
		}
		if en := r.URL.Query().Get("enabled"); en != "" {
			query = query.Where("enabled = ?", en == "true")
		}

		var all []database.DataSource
		query.Order("is_default desc, enabled desc, name asc").Find(&all)
		database.NormalizeDataSourcesTemplateFields(all)
		maskPassword(all)
		populateDatasourceHealthFields(all)

		if hs := r.URL.Query().Get("health_status"); hs != "" {
			filtered := make([]database.DataSource, 0, len(all))
			for _, d := range all {
				if (hs == "unknown" && d.HealthStatus == "") || d.HealthStatus == hs {
					filtered = append(filtered, d)
				}
			}
			all = filtered
		}

		total := len(all)
		start := (page - 1) * pageSize
		if start >= total {
			all = nil
		} else {
			end := start + pageSize
			if end > total {
				end = total
			}
			all = all[start:end]
		}

		writeJSON(w, map[string]interface{}{
			"items":     all,
			"total":     total,
			"page":      page,
			"page_size": pageSize,
		})
	case "POST":
		var d database.DataSource
		if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		if d.Name == "" || d.URL == "" {
			writeError(w, 400, "名称和URL不能为空")
			return
		}
		database.NormalizeDataSourceTemplateFields(&d)
		d.Enabled = true
		d.TemplateIDsRaw = database.EncodeTemplateIDs(d.TemplateIDs)
		d.TemplateID = database.PrimaryTemplateID(d.TemplateIDs)
		database.DB.Create(&d)
		invalidateDSCache()
		log.Printf("[Admin] 创建数据源: id=%d name=%s url=%s", d.ID, d.Name, d.URL)
		w.WriteHeader(201)
		d.Password = ""
		database.NormalizeDataSourceTemplateFields(&d)
		writeJSON(w, d)
	case "PATCH":
		var req struct {
			IDs            []uint `json:"ids"`
			Enabled        *bool  `json:"enabled,omitempty"`
			TemplateID     *uint  `json:"template_id,omitempty"`
			TemplateIDs    []uint `json:"template_ids,omitempty"`
			NotifyChannels string `json:"notify_channels"`
			Username       string `json:"username"`
			Password       string `json:"password"`
			Action         string `json:"action"` // delete, toggle, set-template, set-notify, apply-template, inspect, set-creds
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		if len(req.IDs) == 0 {
			writeError(w, 400, "请选择数据源")
			return
		}
		log.Printf("[Admin] 批量操作数据源: action=%s ids=%v", req.Action, req.IDs)
		switch req.Action {
		case "delete":
			database.DB.Delete(&database.DataSource{}, req.IDs)
		case "toggle":
			if req.Enabled != nil {
				database.DB.Model(&database.DataSource{}).Where("id IN ?", req.IDs).Update("enabled", *req.Enabled)
				log.Printf("[Admin] 数据源 %v 启用状态 -> %v", req.IDs, *req.Enabled)
			}
		case "set-template":
			templateIDs := req.TemplateIDs
			if len(templateIDs) == 0 && req.TemplateID != nil && *req.TemplateID > 0 {
				templateIDs = []uint{*req.TemplateID}
			}
			database.DB.Model(&database.DataSource{}).Where("id IN ?", req.IDs).Updates(map[string]interface{}{
				"template_id":  database.PrimaryTemplateID(templateIDs),
				"template_ids": database.EncodeTemplateIDs(templateIDs),
			})
		case "set-notify":
			database.DB.Model(&database.DataSource{}).Where("id IN ?", req.IDs).Update("notify_channels", req.NotifyChannels)
		case "apply-template":
			var globalTmpl database.InspectionTemplate
			if err := database.DB.Where("name = ?", "全局模板").First(&globalTmpl).Error; err != nil {
				writeError(w, 500, "全局模板不存在")
				return
			}
			database.DB.Model(&database.DataSource{}).Where("id IN ?", req.IDs).Updates(map[string]interface{}{
				"template_id":  globalTmpl.ID,
				"template_ids": database.EncodeTemplateIDs([]uint{globalTmpl.ID}),
			})
		case "inspect":
			var dss []database.DataSource
			database.DB.Find(&dss, "id IN ?", req.IDs)
			for i := range dss {
				go a.runSingleInspect(dss[i])
			}
			writeJSON(w, map[string]interface{}{"success": true, "message": fmt.Sprintf("已启动 %d 个巡检任务", len(dss))})
			return
		case "set-creds":
			updates := map[string]interface{}{}
			if req.Username != "" {
				updates["username"] = req.Username
			}
			if req.Password != "" {
				updates["password"] = req.Password
			}
			if len(updates) > 0 {
				database.DB.Model(&database.DataSource{}).Where("id IN ?", req.IDs).Updates(updates)
			}
		default:
			writeError(w, 400, "不支持的操作")
			return
		}
		invalidateDSCache()
		writeJSON(w, map[string]interface{}{"success": true})
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

var (
	dsCache   []database.DataSource
	dsCacheMu sync.RWMutex
)

func invalidateDSCache() {
	dsCacheMu.Lock()
	defer dsCacheMu.Unlock()
	dsCache = nil
}

func (a *AdminAPI) handleAllDataSources(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	dsCacheMu.RLock()
	if dsCache != nil {
		cached := dsCache
		dsCacheMu.RUnlock()
		result := make([]database.DataSource, len(cached))
		copy(result, cached)
		populateDatasourceHealthFields(result)
		w.Header().Set("X-Cache", "HIT")
		writeJSON(w, result)
		return
	}
	dsCacheMu.RUnlock()

	var ds []database.DataSource
	database.DB.Model(&database.DataSource{}).
		Order("is_default desc, enabled desc, name asc").
		Find(&ds)
	database.NormalizeDataSourcesTemplateFields(ds)
	maskPassword(ds)
	populateDatasourceHealthFields(ds)

	dsCacheMu.Lock()
	dsCache = ds
	dsCacheMu.Unlock()

	w.Header().Set("X-Cache", "MISS")
	writeJSON(w, ds)
}

func (a *AdminAPI) handleDataSourceByID(w http.ResponseWriter, r *http.Request) {
	// Check for sub-routes first
	if strings.HasSuffix(r.URL.Path, "/bind-metrics") {
		a.handleBindMetrics(w, r)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/test") {
		a.handleTestDatasource(w, r)
		return
	}
	id, err := getLastPathID(r.URL.Path)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	switch r.Method {
	case "GET":
		var d database.DataSource
		if database.DB.First(&d, id).Error != nil {
			writeError(w, 404, "数据源不存在")
			return
		}
		database.NormalizeDataSourceTemplateFields(&d)
		d.Password = ""
		items := []database.DataSource{d}
		populateDatasourceHealthFields(items)
		d = items[0]
		writeJSON(w, d)
	case "PUT":
		var d database.DataSource
		if database.DB.First(&d, id).Error != nil {
			writeError(w, 404, "数据源不存在")
			return
		}
		var upd map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		delete(upd, "id")
		delete(upd, "created_at")
		delete(upd, "updated_at")
		delete(upd, "health_status")
		delete(upd, "report_status")
		delete(upd, "last_report_at")
		delete(upd, "connection_status")
		delete(upd, "connection_checked_at")
		delete(upd, "template_ids_raw")
		if pw, ok := upd["password"]; ok {
			if pw == nil {
				delete(upd, "password")
			} else if s, ok := pw.(string); ok && s == "" {
				delete(upd, "password")
			}
		}
		templateIDs := extractTemplateIDsFromPayload(upd["template_ids"])
		_, hasTemplateID := upd["template_id"]
		if len(templateIDs) == 0 {
			if templateID := extractTemplateIDFromPayload(upd["template_id"]); templateID != nil {
				templateIDs = []uint{*templateID}
			}
		}
		if _, ok := upd["template_ids"]; ok || hasTemplateID {
			upd["template_ids"] = database.EncodeTemplateIDs(templateIDs)
			upd["template_id"] = database.PrimaryTemplateID(templateIDs)
		}
		database.DB.Model(&d).Updates(upd)
		database.DB.First(&d, id)
		invalidateDSCache()
		log.Printf("[Admin] 更新数据源: id=%d name=%s", id, d.Name)
		database.NormalizeDataSourceTemplateFields(&d)
		d.Password = ""
		writeJSON(w, d)
	case "DELETE":
		var d database.DataSource
		database.DB.First(&d, id)
		database.DB.Delete(&database.DataSource{}, id)
		invalidateDSCache()
		log.Printf("[Admin] 删除数据源: id=%d name=%s", id, d.Name)
		w.WriteHeader(204)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleImportDatasource(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var req struct {
		YAMLContent string `json:"yaml_content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.YAMLContent == "" {
		writeError(w, 400, "请提供YAML内容")
		return
	}

	imported := 0
	lines := strings.Split(req.YAMLContent, "\n")
	var currentDS *database.DataSource
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- name:") {
			if currentDS != nil && currentDS.Name != "" && currentDS.URL != "" {
				database.DB.Create(&currentDS)
				imported++
			}
			currentDS = &database.DataSource{}
			currentDS.Name = strings.TrimSpace(strings.TrimPrefix(trimmed, "- name:"))
		} else if currentDS != nil {
			if strings.HasPrefix(trimmed, "url:") {
				currentDS.URL = strings.TrimSpace(strings.TrimPrefix(trimmed, "url:"))
			} else if strings.HasPrefix(trimmed, "username:") {
				currentDS.Username = strings.TrimSpace(strings.TrimPrefix(trimmed, "username:"))
			} else if strings.HasPrefix(trimmed, "password:") {
				currentDS.Password = strings.TrimSpace(strings.TrimPrefix(trimmed, "password:"))
			}
		}
	}
	if currentDS != nil && currentDS.Name != "" && currentDS.URL != "" {
		database.DB.Create(&currentDS)
		imported++
	}

	invalidateDSCache()
	writeJSON(w, map[string]interface{}{"imported": imported, "message": fmt.Sprintf("成功导入 %d 个数据源", imported)})
	log.Printf("[Admin] 批量导入数据源完成: %d 个", imported)
}

func (a *AdminAPI) handleApplyTemplate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var req struct {
		DatasourceID uint `json:"datasource_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.DatasourceID == 0 {
		writeError(w, 400, "请提供数据源ID")
		return
	}

	var ds database.DataSource
	if database.DB.First(&ds, req.DatasourceID).Error != nil {
		writeError(w, 404, "数据源不存在")
		return
	}

	// 查找全局模板
	var globalTmpl database.InspectionTemplate
	if err := database.DB.Where("name = ?", "全局模板").First(&globalTmpl).Error; err != nil {
		writeError(w, 500, "全局模板不存在，请重新初始化数据库")
		return
	}

	database.DB.Model(&ds).Updates(map[string]interface{}{
		"template_id":  globalTmpl.ID,
		"template_ids": database.EncodeTemplateIDs([]uint{globalTmpl.ID}),
	})
	invalidateDSCache()

	var count int64
	database.DB.Model(&database.InspectionTemplateMetric{}).Where("template_id = ?", globalTmpl.ID).Count(&count)

	writeJSON(w, map[string]interface{}{
		"message": fmt.Sprintf("已为数据源「%s」绑定全局模板（%d 个指标）", ds.Name, count),
	})
}

func (a *AdminAPI) handleNotifications(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		if page < 1 {
			page = 1
		}
		if pageSize < 1 || pageSize > 200 {
			pageSize = 20
		}

		query := database.DB.Model(&database.NotificationChannel{})
		if kw := r.URL.Query().Get("keyword"); kw != "" {
			query = query.Where("name LIKE ?", "%"+kw+"%")
		}
		if ct := r.URL.Query().Get("channel_type"); ct != "" {
			query = query.Where("channel_type = ?", ct)
		}

		var total int64
		query.Count(&total)

		var nc []database.NotificationChannel
		query.Order("channel_type asc").Offset((page - 1) * pageSize).Limit(pageSize).Find(&nc)

		for i := range nc {
			nc[i].ConfigJSON = maskNotificationConfig(nc[i].ChannelType, nc[i].ConfigJSON)
		}

		writeJSON(w, map[string]interface{}{
			"items":     nc,
			"total":     total,
			"page":      page,
			"page_size": pageSize,
		})
	case "POST":
		var n database.NotificationChannel
		if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		if n.ChannelType == "" || n.Name == "" {
			writeError(w, 400, "渠道类型和名称不能为空")
			return
		}
		database.DB.Create(&n)
		w.WriteHeader(201)
		writeJSON(w, n)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleNotificationByID(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/test") {
		a.handleTestNotification(w, r)
		return
	}
	id, err := getLastPathID(r.URL.Path)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	switch r.Method {
	case "GET":
		var n database.NotificationChannel
		if database.DB.First(&n, id).Error != nil {
			writeError(w, 404, "通知渠道不存在")
			return
		}
		n.ConfigJSON = maskNotificationConfig(n.ChannelType, n.ConfigJSON)
		writeJSON(w, n)
	case "PUT":
		var n database.NotificationChannel
		if database.DB.First(&n, id).Error != nil {
			writeError(w, 404, "通知渠道不存在")
			return
		}

		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			writeError(w, 400, "读取请求体失败")
			return
		}

		var bodyFields map[string]interface{}
		if err := json.Unmarshal(bodyBytes, &bodyFields); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}

		updates := map[string]interface{}{}
		if v, ok := bodyFields["channel_type"]; ok {
			updates["channel_type"] = v
		}
		if v, ok := bodyFields["name"]; ok {
			updates["name"] = v
		}
		if _, ok := bodyFields["enabled"]; ok {
			updates["enabled"] = bodyFields["enabled"]
		}
		if v, ok := bodyFields["config_json"]; ok {
			rawJSON, _ := v.(string)
			ct := n.ChannelType
			if ctVal, ok := bodyFields["channel_type"].(string); ok && ctVal != "" {
				ct = ctVal
			}
			updates["config_json"] = restoreSensitiveFields(ct, n.ConfigJSON, rawJSON)
		}

		if len(updates) > 0 {
			database.DB.Model(&n).Updates(updates)
		}

		database.DB.First(&n, id)
		n.ConfigJSON = maskNotificationConfig(n.ChannelType, n.ConfigJSON)
		writeJSON(w, n)
	case "DELETE":
		database.DB.Delete(&database.NotificationChannel{}, id)
		w.WriteHeader(204)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleAllNotifications(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var nc []database.NotificationChannel
	database.DB.Order("channel_type asc").Find(&nc)
	for i := range nc {
		nc[i].ConfigJSON = maskNotificationConfig(nc[i].ChannelType, nc[i].ConfigJSON)
	}
	writeJSON(w, nc)
}

func (a *AdminAPI) handleCronJobs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		var jobs []database.CronJob
		database.DB.Order("created_at desc").Find(&jobs)
		writeJSON(w, jobs)
	case "POST":
		var j database.CronJob
		if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		if j.Name == "" || j.Schedule == "" {
			writeError(w, 400, "名称和调度表达式不能为空")
			return
		}
		parser := cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
		if _, err := parser.Parse(j.Schedule); err != nil {
			writeError(w, 400, "调度表达式格式无效: "+err.Error())
			return
		}
		database.DB.Create(&j)
		startGlobalScheduler(a.config, a.collector)
		w.WriteHeader(201)
		writeJSON(w, j)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleCronJobByID(w http.ResponseWriter, r *http.Request) {
	id, err := getLastPathID(r.URL.Path)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	switch r.Method {
	case "GET":
		var j database.CronJob
		if database.DB.First(&j, id).Error != nil {
			writeError(w, 404, "定时任务不存在")
			return
		}
		writeJSON(w, j)
	case "PUT":
		var j database.CronJob
		if database.DB.First(&j, id).Error != nil {
			writeError(w, 404, "定时任务不存在")
			return
		}
		var upd database.CronJob
		if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		upd.ID = j.ID
		upd.CreatedAt = j.CreatedAt
		database.DB.Save(&upd)
		startGlobalScheduler(a.config, a.collector)
		writeJSON(w, upd)
	case "DELETE":
		database.DB.Delete(&database.CronJob{}, id)
		startGlobalScheduler(a.config, a.collector)
		w.WriteHeader(204)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleReports(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		if page < 1 {
			page = 1
		}
		if pageSize < 1 || pageSize > 200 {
			pageSize = 20
		}

		query := database.DB.Model(&database.ReportRecord{})
		if kw := r.URL.Query().Get("keyword"); kw != "" {
			query = query.Where("title LIKE ? OR datasource_name LIKE ?", "%"+kw+"%", "%"+kw+"%")
		}
		if st := r.URL.Query().Get("status"); st != "" {
			query = query.Where("status = ?", st)
		}

		var total int64
		query.Count(&total)

		var reports []database.ReportRecord
		query.Order("created_at desc").Offset((page - 1) * pageSize).Limit(pageSize).Find(&reports)

		writeJSON(w, map[string]interface{}{
			"items":     reports,
			"total":     total,
			"page":      page,
			"page_size": pageSize,
		})
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleReportByID(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		writeError(w, 400, "无效的报告路径")
		return
	}
	last := parts[len(parts)-1]
	idStr := parts[len(parts)-2]
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		writeError(w, 400, "无效的报告ID")
		return
	}

	switch last {
	case "content":
		a.handleReportContent(w, r, uint(id))
	case "export":
		a.handleReportExport(w, r, uint(id))
	default:
		a.handleReportDelete(w, r, uint(id))
	}
}

func (a *AdminAPI) handleReportDelete(w http.ResponseWriter, r *http.Request, id uint) {
	if r.Method != "DELETE" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var rec database.ReportRecord
	if database.DB.First(&rec, id).Error != nil {
		writeError(w, 404, "报告不存在")
		return
	}
	os.Remove(rec.FilePath)
	database.DB.Delete(&database.ReportRecord{}, id)
	w.WriteHeader(204)
}

func buildExportReport(rec database.ReportRecord) (report.ExportReport, error) {
	exp := report.ExportReport{
		Title:      rec.Title,
		Datasource: rec.DatasourceName,
		CreatedAt:  rec.CreatedAt,
		Status:     rec.Status,
		Content:    rec.Content,
	}
	if rec.MetricsJSON != "" {
		var snap DatasourceHealthSnapshot
		if err := json.Unmarshal([]byte(rec.MetricsJSON), &snap); err != nil {
			return exp, fmt.Errorf("解析报告指标数据失败: %w", err)
		}
		for _, m := range snap.Metrics {
			exp.Metrics = append(exp.Metrics, report.ExportMetric{
				MetricName:    m.MetricName,
				TypeName:      m.TypeName,
				Status:        m.Status,
				Value:         m.Value,
				Unit:          m.Unit,
				Threshold:     m.Threshold,
				ThresholdType: m.ThresholdType,
				Labels:        m.Labels,
			})
		}
	}
	return exp, nil
}

func (a *AdminAPI) handleReportContent(w http.ResponseWriter, r *http.Request, id uint) {
	var rec database.ReportRecord
	if database.DB.First(&rec, id).Error != nil {
		writeError(w, 404, "报告不存在")
		return
	}
	switch r.Method {
	case "GET":
		content := rec.Content
		if strings.TrimSpace(content) == "" {
			exp, err := buildExportReport(rec)
			if err != nil {
				writeError(w, 500, err.Error())
				return
			}
			content = report.GenerateDefaultMarkdown(exp)
		}
		writeJSON(w, map[string]string{"content": content})
	case "PUT":
		var req struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		if err := database.DB.Model(&rec).Update("content", req.Content).Error; err != nil {
			writeError(w, 500, fmt.Sprintf("保存报告内容失败: %v", err))
			return
		}
		writeJSON(w, map[string]string{"ok": "saved"})
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleReportExport(w http.ResponseWriter, r *http.Request, id uint) {
	if r.Method != "GET" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var rec database.ReportRecord
	if database.DB.First(&rec, id).Error != nil {
		writeError(w, 404, "报告不存在")
		return
	}
	exp, err := buildExportReport(rec)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}

	format := r.URL.Query().Get("format")
	if format == "" {
		format = "md"
	}
	baseName := strings.TrimSuffix(filepath.Base(rec.FilePath), filepath.Ext(rec.FilePath))
	if baseName == "" || baseName == "." {
		baseName = fmt.Sprintf("inspection_report_%d", rec.ID)
	}

	switch format {
	case "docx", "word":
		markdown := report.BuildMarkdown(exp)
		tmpDir, err := os.MkdirTemp("", "promai-export-*")
		if err != nil {
			writeError(w, 500, "创建临时目录失败")
			return
		}
		defer os.RemoveAll(tmpDir)
		outPath := filepath.Join(tmpDir, baseName+".docx")
		if err := report.MarkdownToDocx(markdown, outPath); err != nil {
			writeError(w, 500, fmt.Sprintf("生成 Word 文档失败: %v", err))
			return
		}
		downloadFile(w, outPath, baseName+".docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document")
	case "md", "markdown":
		markdown := report.BuildMarkdown(exp)
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s.md", url.PathEscape(baseName)))
		w.Write([]byte(markdown))
	default:
		writeError(w, 400, "不支持的导出格式，支持 md / docx")
	}
}

func downloadFile(w http.ResponseWriter, path, filename, contentType string) {
	data, err := os.ReadFile(path)
	if err != nil {
		writeError(w, 500, "读取导出文件失败")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", url.PathEscape(filename)))
	// 不显式设置 Content-Length：gzip 中间件会压缩 body，显式长度会导致响应截断（浏览器 Network Error）
	if _, err := w.Write(data); err != nil {
		log.Printf("写入导出文件响应失败: %v", err)
	}
}

func (a *AdminAPI) handleMetricTypes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		filterDS := r.URL.Query().Get("datasource_id")

		var mTypes []database.MetricType
		database.DB.Order("sort_order asc, id asc").Find(&mTypes)

		configMap := make(map[uint][]database.MetricConfig)
		if filterDS != "" {
			var ds database.DataSource
			if database.DB.First(&ds, filterDS).Error == nil {
				database.NormalizeDataSourceTemplateFields(&ds)
				configs, err := loadEffectiveMetricConfigs(&ds)
				if err != nil {
					writeError(w, 500, fmt.Sprintf("加载数据源指标失败: %v", err))
					return
				}
				for _, cfg := range configs {
					configMap[cfg.MetricTypeID] = append(configMap[cfg.MetricTypeID], cfg)
				}
			}
		} else {
			for i := range mTypes {
				var configs []database.MetricConfig
				database.DB.Where("metric_type_id = ?", mTypes[i].ID).
					Order("sort_order asc, id asc").
					Find(&configs)
				configMap[mTypes[i].ID] = configs
			}
		}

		for i := range mTypes {
			if configs, ok := configMap[mTypes[i].ID]; ok {
				mTypes[i].Configs = configs
			} else {
				mTypes[i].Configs = []database.MetricConfig{}
			}
		}
		writeJSON(w, mTypes)
	case "POST":
		var mt database.MetricType
		if err := json.NewDecoder(r.Body).Decode(&mt); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		if mt.TypeName == "" {
			writeError(w, 400, "类型名称不能为空")
			return
		}
		database.DB.Create(&mt)
		w.WriteHeader(201)
		writeJSON(w, mt)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleMetricTypeByID(w http.ResponseWriter, r *http.Request) {
	id, err := getLastPathID(r.URL.Path)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	switch r.Method {
	case "PUT":
		var mt database.MetricType
		if database.DB.First(&mt, id).Error != nil {
			writeError(w, 404, "指标类型不存在")
			return
		}
		var upd database.MetricType
		if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		upd.ID = mt.ID
		upd.CreatedAt = mt.CreatedAt
		database.DB.Save(&upd)
		writeJSON(w, upd)
	case "DELETE":
		var mcIDs []uint
		database.DB.Model(&database.MetricConfig{}).Where("metric_type_id = ?", id).Pluck("id", &mcIDs)
		if len(mcIDs) > 0 {
			database.DB.Where("metric_config_id IN ?", mcIDs).Delete(&database.InspectionTemplateMetric{})
		}
		database.DB.Where("metric_type_id = ?", id).Delete(&database.MetricConfig{})
		database.DB.Delete(&database.MetricType{}, id)
		w.WriteHeader(204)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleMetricConfigs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "POST":
		var mc database.MetricConfig
		if err := json.NewDecoder(r.Body).Decode(&mc); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		if mc.Name == "" || mc.Query == "" {
			writeError(w, 400, "名称和查询语句不能为空")
			return
		}
		database.DB.Create(&mc)
		w.WriteHeader(201)
		writeJSON(w, mc)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleMetricConfigByID(w http.ResponseWriter, r *http.Request) {
	id, err := getLastPathID(r.URL.Path)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	switch r.Method {
	case "PUT":
		var mc database.MetricConfig
		if database.DB.First(&mc, id).Error != nil {
			writeError(w, 404, "指标配置不存在")
			return
		}
		var upd database.MetricConfig
		if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		upd.ID = mc.ID
		upd.CreatedAt = mc.CreatedAt
		database.DB.Save(&upd)
		writeJSON(w, upd)
	case "DELETE":
		database.DB.Delete(&database.MetricConfig{}, id)
		w.WriteHeader(204)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleValidatePromQL(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var req struct {
		DatasourceID uint   `json:"datasource_id"`
		Query        string `json:"query"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Query == "" {
		writeError(w, 400, "请提供 PromQL 查询语句")
		return
	}

	promURL := a.config.PrometheusURL
	promUser := a.config.PrometheusUsername
	promPass := a.config.PrometheusPassword

	if req.DatasourceID > 0 {
		var ds database.DataSource
		if database.DB.First(&ds, req.DatasourceID).Error == nil {
			promURL = ds.URL
			promUser = ds.Username
			promPass = ds.Password
		}
	}

	client, err := prometheus.NewClient(promURL, promUser, promPass)
	if err != nil {
		writeError(w, 500, fmt.Sprintf("创建 Prometheus 客户端失败: %v", err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result, _, err := client.API.Query(ctx, req.Query, time.Now())
	if err != nil {
		writeJSON(w, map[string]interface{}{
			"valid":   false,
			"error":   err.Error(),
			"message": "PromQL 语法错误或查询失败",
		})
		return
	}

	switch v := result.(type) {
	case model.Vector:
		var samples []map[string]interface{}
		labelSet := make(map[string]bool)

		for _, sample := range v {
			labels := make(map[string]string)
			for k, val := range sample.Metric {
				labels[string(k)] = string(val)
				labelSet[string(k)] = true
			}
			samples = append(samples, map[string]interface{}{
				"labels": labels,
				"value":  float64(sample.Value),
			})
		}

		// Collect all unique label names
		var labels []string
		for l := range labelSet {
			labels = append(labels, l)
		}

		writeJSON(w, map[string]interface{}{
			"valid":   true,
			"type":    "vector",
			"labels":  labels,
			"count":   len(samples),
			"samples": samples[:min(len(samples), 10)],
		})
	case model.Matrix:
		writeJSON(w, map[string]interface{}{
			"valid":   true,
			"type":    "matrix",
			"message": "查询返回范围数据（Matrix），建议使用即时查询",
		})
	case *model.Scalar:
		writeJSON(w, map[string]interface{}{
			"valid": true,
			"type":  "scalar",
			"value": float64(v.Value),
		})
	default:
		writeJSON(w, map[string]interface{}{
			"valid":   true,
			"type":    "unknown",
			"message": fmt.Sprintf("未知返回类型: %T", result),
		})
	}
}

func (a *AdminAPI) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		var settings []database.AppSetting
		database.DB.Find(&settings)
		m := make(map[string]string)
		hasNewFormat := false
		for _, s := range settings {
			if s.Key == "ai_models" {
				hasNewFormat = true
				// 脱敏模型中所有 API Key
				var models []config.AIModelConfig
				if json.Unmarshal([]byte(s.Value), &models) == nil {
					for i := range models {
						if models[i].APIKey != "" {
							models[i].APIKey = "********"
							m["ai_api_key_configured"] = "true"
						}
					}
					if b, err := json.Marshal(models); err == nil {
						m["ai_models"] = string(b)
					}
				}
			} else if s.Key == "ai_api_key" {
				if s.Value != "" {
					m["ai_api_key"] = "********"
					m["ai_api_key_configured"] = "true"
				}
			} else {
				m[s.Key] = s.Value
			}
		}
		// 旧格式兼容 — 从单个 key 构造 ai_models
		if !hasNewFormat {
			provider, hasP := m["ai_provider"]
			model, hasM := m["ai_model"]
			baseURL, hasB := m["ai_base_url"]
			_, hasK := m["ai_api_key"]
			level, hasL := m["ai_thinking_level"]
			tokens, hasT := m["ai_max_tokens"]
			if hasP || hasM || hasB || hasK || hasL || hasT {
				mc := config.AIModelConfig{Name: "default"}
				if hasP {
					mc.Provider = provider
				}
				if hasM {
					mc.Model = model
				}
				if hasB {
					mc.BaseURL = baseURL
				}
				if hasL {
					mc.ThinkingLevel = level
				}
				if hasT {
					fmt.Sscanf(tokens, "%d", &mc.MaxTokens)
				}
				if b, _ := json.Marshal([]config.AIModelConfig{mc}); b != nil {
					m["ai_models"] = string(b)
				}
				m["ai_default_model"] = "default"
			}
		}
		writeJSON(w, m)
	case "PUT":
		var updates map[string]string
		if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		for k, v := range updates {
			if k == "ai_models" {
				// 解析、加密 API Key、写回 DB
				var models []config.AIModelConfig
				if err := json.Unmarshal([]byte(v), &models); err != nil {
					writeError(w, 400, "ai_models 格式错误")
					return
				}
				// 加载旧的 models 以保留未修改的 Key
				var oldRaw string
				var oldSetting database.AppSetting
				if database.DB.Where("key = ?", "ai_models").First(&oldSetting).Error == nil {
					oldRaw = oldSetting.Value
				}
				var oldModels []config.AIModelConfig
				json.Unmarshal([]byte(oldRaw), &oldModels)
				oldMap := make(map[string]string)
				for _, om := range oldModels {
					oldMap[om.Name] = om.APIKey
				}
				for i := range models {
					if models[i].APIKey == "" || models[i].APIKey == "********" {
						// 保持已有值（加密或明文）
						if oldKey, ok := oldMap[models[i].Name]; ok {
							models[i].APIKey = oldKey
						} else {
							models[i].APIKey = ""
						}
					} else {
						encrypted, err := piagent.EncryptAPIKey(models[i].APIKey, a.jwtSecret)
						if err != nil {
							writeError(w, 500, "加密 API Key 失败")
							return
						}
						models[i].APIKey = "enc:" + encrypted
					}
				}
				encBytes, _ := json.Marshal(models)
				v = string(encBytes)
			} else if k == "ai_api_key" {
				if v == "" || v == "********" {
					continue
				}
				encrypted, err := piagent.EncryptAPIKey(v, a.jwtSecret)
				if err != nil {
					writeError(w, 500, "加密 API Key 失败")
					return
				}
				v = "enc:" + encrypted
			}
			var s database.AppSetting
			if database.DB.Where("key = ?", k).First(&s).Error != nil {
				database.DB.Create(&database.AppSetting{Key: k, Value: v})
			} else {
				database.DB.Model(&s).Update("value", v)
			}
			// 同步到内存中的配置
			if k == "cron_schedule" && a.config != nil {
				a.config.CronSchedule = v
			}
			a.syncAIConfigSetting(k, v)
		}
		// 如果更新了定时调度，重启调度器
		if _, ok := updates["cron_schedule"]; ok {
			log.Printf("[Admin] 更新定时调度: %s", updates["cron_schedule"])
			startGlobalScheduler(a.config, a.collector)
		}
		if _, ok := updates["ai_enabled"]; ok {
			log.Printf("[Admin] AI 助手启用状态: %s", updates["ai_enabled"])
		}
		if _, ok := updates["ai_models"]; ok {
			log.Printf("[Admin] AI 模型配置已更新")
		}
		writeJSON(w, updates)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) syncAIConfigSetting(key, value string) {
	if a.config == nil {
		return
	}
	switch key {
	case "ai_enabled":
		a.config.AI.Enabled = value == "true"
	case "ai_default_model":
		a.config.AI.DefaultModel = value
	case "ai_models":
		var models []config.AIModelConfig
		if json.Unmarshal([]byte(value), &models) == nil {
			for i := range models {
				if strings.HasPrefix(models[i].APIKey, "enc:") {
					decrypted, err := piagent.DecryptAPIKey(strings.TrimPrefix(models[i].APIKey, "enc:"), a.jwtSecret)
					if err == nil {
						models[i].APIKey = decrypted
					}
				}
			}
			if len(models) > 0 {
				a.config.AI.Models = models
			}
		}
	case "ai_api_key":
		// 旧格式兼容 — 构建一个默认模型
		models := make([]config.AIModelConfig, len(a.config.AI.Models))
		copy(models, a.config.AI.Models)
		if len(models) == 0 {
			models = []config.AIModelConfig{{Name: "default"}}
		}
		m := &models[0]
		if strings.HasPrefix(value, "enc:") {
			decrypted, err := piagent.DecryptAPIKey(strings.TrimPrefix(value, "enc:"), a.jwtSecret)
			if err == nil {
				m.APIKey = decrypted
			}
		} else if value != "" && value != "********" {
			m.APIKey = value
		}
		a.config.AI.Models = models
	case "ai_provider":
		models := make([]config.AIModelConfig, len(a.config.AI.Models))
		copy(models, a.config.AI.Models)
		if len(models) == 0 {
			models = []config.AIModelConfig{{Name: "default"}}
		}
		models[0].Provider = value
		a.config.AI.Models = models
	case "ai_model":
		models := make([]config.AIModelConfig, len(a.config.AI.Models))
		copy(models, a.config.AI.Models)
		if len(models) == 0 {
			models = []config.AIModelConfig{{Name: "default"}}
		}
		models[0].Model = value
		a.config.AI.Models = models
	case "ai_base_url":
		models := make([]config.AIModelConfig, len(a.config.AI.Models))
		copy(models, a.config.AI.Models)
		if len(models) == 0 {
			models = []config.AIModelConfig{{Name: "default"}}
		}
		models[0].BaseURL = value
		a.config.AI.Models = models
	case "ai_thinking_level":
		models := make([]config.AIModelConfig, len(a.config.AI.Models))
		copy(models, a.config.AI.Models)
		if len(models) == 0 {
			models = []config.AIModelConfig{{Name: "default"}}
		}
		models[0].ThinkingLevel = value
		a.config.AI.Models = models
	case "ai_max_tokens":
		models := make([]config.AIModelConfig, len(a.config.AI.Models))
		copy(models, a.config.AI.Models)
		if len(models) == 0 {
			models = []config.AIModelConfig{{Name: "default"}}
		}
		fmt.Sscanf(value, "%d", &models[0].MaxTokens)
		a.config.AI.Models = models
	}
}

func (a *AdminAPI) handleInspect(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var req struct {
		DatasourceID    uint   `json:"datasource_id"`
		DatasourceURL   string `json:"datasource_url"`
		WechatBotKey    string `json:"wechat_bot_key"`
		ToUser          string `json:"touser"`
		MetricConfigIDs []uint `json:"metric_config_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "请求体格式错误")
		return
	}

	promURL := a.config.PrometheusURL
	promUser := a.config.PrometheusUsername
	promPass := a.config.PrometheusPassword

	ds, promURLResolved, promUserResolved, promPassResolved := resolveDatasourceConnection(a.config, req.DatasourceID, req.DatasourceURL)
	promURL = promURLResolved
	promUser = promUserResolved
	promPass = promPassResolved

	taskID := newTaskID()
	log.Printf("[Admin] 触发巡检: datasource_id=%d url=%s task_id=%s", req.DatasourceID, promURL, taskID)
	task := &InspectTask{
		ID:        taskID,
		Status:    "running",
		Message:   "巡检任务已创建，正在执行...",
		CreatedAt: time.Now(),
	}
	inspectTasksMu.Lock()
	inspectTasks[taskID] = task
	inspectTasksMu.Unlock()

	dsName := promURL
	if ds != nil {
		dsName = ds.Name
	}
	database.DB.Create(&database.InspectRecord{
		TaskID: taskID,
		Status: "running",
		DatasourceID: func() *uint {
			if req.DatasourceID > 0 {
				return &req.DatasourceID
			}
			return nil
		}(),
		DatasourceName: dsName,
		Message:        "巡检任务已创建，正在执行...",
		StartedAt:      time.Now(),
	})

	writeJSON(w, map[string]interface{}{
		"success": true,
		"task_id": taskID,
		"message": "巡检任务已创建",
	})

	go a.runInspect(task, promURL, promUser, promPass, req)
}

func (a *AdminAPI) runInspect(task *InspectTask, promURL, promUser, promPass string, req struct {
	DatasourceID    uint   `json:"datasource_id"`
	DatasourceURL   string `json:"datasource_url"`
	WechatBotKey    string `json:"wechat_bot_key"`
	ToUser          string `json:"touser"`
	MetricConfigIDs []uint `json:"metric_config_ids"`
}) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	runtimeDS, _, _, _ := resolveDatasourceConnection(a.config, req.DatasourceID, req.DatasourceURL)

	done := make(chan struct{})
	var runErr error
	var data *report.ReportData
	var reportPath string

	go func() {
		defer close(done)
		checkTime := time.Now()

		client, err := prometheus.NewClient(promURL, promUser, promPass)
		if err != nil {
			runErr = fmt.Errorf("创建Prometheus客户端失败: %v", err)
			return
		}

		// 检查连通性，不可用则立即终止
		hcCtx, hcCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := client.HealthCheck(hcCtx); err != nil {
			hcCancel()
			if runtimeDS != nil {
				database.DB.Model(&database.DataSource{}).Where("id = ?", runtimeDS.ID).Updates(map[string]interface{}{
					"connection_status":     "unknown",
					"connection_checked_at": &checkTime,
				})
				invalidateDSCache()
			}
			runErr = fmt.Errorf("数据源 %s 不可用: %v", promURL, err)
			return
		}
		hcCancel()
		if runtimeDS != nil {
			database.DB.Model(&database.DataSource{}).Where("id = ?", runtimeDS.ID).Updates(map[string]interface{}{
				"connection_status":     "online",
				"connection_checked_at": &checkTime,
			})
			invalidateDSCache()
		}

		activeConfig := a.config
		if len(req.MetricConfigIDs) > 0 {
			var selectedConfigs []database.MetricConfig
			database.DB.Where("id IN ?", req.MetricConfigIDs).Find(&selectedConfigs)
			if len(selectedConfigs) > 0 {
				activeConfig = buildRuntimeMetricConfig(activeConfig, runtimeDS, selectedConfigs)
			}
		} else if runtimeDS != nil {
			activeConfig = buildRuntimeMetricConfig(activeConfig, runtimeDS, nil)
		}

		dataCollector := metrics.NewCollectorWithURL(client.API, activeConfig, promURL)
		data, runErr = dataCollector.CollectMetrics()
		if runErr != nil {
			runErr = fmt.Errorf("收集指标失败: %v", runErr)
			return
		}
		data.Datasource = promURL
		setLatestReport(promURL, reportDataToHealth(data))

		reportPath, runErr = report.GenerateReport(*data)
		if runErr != nil {
			runErr = fmt.Errorf("生成报告失败: %v", runErr)
			return
		}

		if req.WechatBotKey != "" {
			alertSummary := notify.CalculateAlertSummary(*data)
			proxyURL := ""
			if a.config.Notifications.WeChatWork.ProxyURL != "" {
				proxyURL = a.config.Notifications.WeChatWork.ProxyURL
			}
			projectName := data.Project
			if projectName == "" {
				projectName = a.config.ProjectName
			}
			notify.SendWeChatWorkWithWebhook(context.Background(), req.WechatBotKey, proxyURL, reportPath, projectName, promURL, alertSummary)
		}

		if req.DatasourceID > 0 {
			var ds database.DataSource
			if database.DB.First(&ds, req.DatasourceID).Error == nil && ds.NotifyChannels != "" {
				var channelIDs []uint
				if err := json.Unmarshal([]byte(ds.NotifyChannels), &channelIDs); err == nil && len(channelIDs) > 0 {
					var channels []database.NotificationChannel
					database.DB.Where("id IN ? AND enabled = ?", channelIDs, true).Find(&channels)
					alertSummary := notify.CalculateAlertSummary(*data)
					for _, ch := range channels {
						log.Printf("[通知] 数据源通知渠道: id=%d type=%s name=%s", ch.ID, ch.ChannelType, ch.Name)
						sendSingleNotification(ch, reportPath, data.Datasource, alertSummary, data)
					}
				}
			} else {
				sendNotifications(a.config, reportPath, data)
			}
		} else {
			sendNotifications(a.config, reportPath, data)
		}

		database.DB.Create(&database.ReportRecord{
			Title:          fmt.Sprintf("巡检报告 - %s", time.Now().Format("2006-01-02 15:04")),
			DatasourceName: promURL,
			FilePath:       reportPath,
			FileSize:       getFileSize(reportPath),
			TotalMetrics:   countMetrics(data),
			AlertCount:     countAlerts(data),
			CriticalCount:  countCritical(data),
			WarningCount:   countWarning(data),
			Status:         getReportStatus(data),
			MetricsJSON:    buildHealthSnapshot(data),
		})
	}()

	select {
	case <-done:
		inspectTasksMu.Lock()
		if runErr != nil {
			task.Status = "failed"
			task.Error = runErr.Error()
			database.DB.Model(&database.InspectRecord{}).Where("task_id = ?", task.ID).Updates(map[string]interface{}{
				"status": "failed", "error": runErr.Error(), "completed_at": time.Now(),
			})
		} else {
			reportURL := "/api/promai/reports/" + filepath.Base(reportPath)
			task.Status = "completed"
			task.ReportURL = reportURL
			task.Message = "巡检完成"
			database.DB.Model(&database.InspectRecord{}).Where("task_id = ?", task.ID).Updates(map[string]interface{}{
				"status": "completed", "message": "巡检完成", "report_url": reportURL, "completed_at": time.Now(),
			})
		}
		inspectTasksMu.Unlock()
	case <-ctx.Done():
		inspectTasksMu.Lock()
		task.Status = "failed"
		task.Error = "巡检超时（10分钟）"
		database.DB.Model(&database.InspectRecord{}).Where("task_id = ?", task.ID).Updates(map[string]interface{}{
			"status": "failed", "error": "巡检超时（10分钟）", "completed_at": time.Now(),
		})
		inspectTasksMu.Unlock()
	}
}

func (a *AdminAPI) runSingleInspect(ds database.DataSource) {
	taskID := newTaskID()
	task := &InspectTask{
		ID:        taskID,
		Status:    "running",
		Message:   "巡检任务已创建，正在执行...",
		CreatedAt: time.Now(),
	}
	inspectTasksMu.Lock()
	inspectTasks[taskID] = task
	inspectTasksMu.Unlock()

	database.DB.Create(&database.InspectRecord{
		TaskID:         taskID,
		Status:         "running",
		DatasourceID:   &ds.ID,
		DatasourceName: ds.Name,
		Message:        "巡检任务已创建，正在执行...",
		StartedAt:      time.Now(),
	})

	req := struct {
		DatasourceID    uint   `json:"datasource_id"`
		DatasourceURL   string `json:"datasource_url"`
		WechatBotKey    string `json:"wechat_bot_key"`
		ToUser          string `json:"touser"`
		MetricConfigIDs []uint `json:"metric_config_ids"`
	}{DatasourceID: ds.ID}
	a.runInspect(task, ds.URL, ds.Username, ds.Password, req)
}

func (a *AdminAPI) handleInspectTask(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 5 {
		writeError(w, 400, "缺少任务 ID")
		return
	}
	taskID := parts[4]

	inspectTasksMu.RLock()
	task, ok := inspectTasks[taskID]
	inspectTasksMu.RUnlock()

	if !ok {
		writeError(w, 404, "任务不存在")
		return
	}
	writeJSON(w, task)
}

func (a *AdminAPI) handleInspectRecords(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 20
	}

	query := database.DB.Model(&database.InspectRecord{})
	if kw := r.URL.Query().Get("keyword"); kw != "" {
		query = query.Where("datasource_name LIKE ? OR message LIKE ?", "%"+kw+"%", "%"+kw+"%")
	}
	if st := r.URL.Query().Get("status"); st != "" {
		query = query.Where("status = ?", st)
	}

	var total int64
	query.Count(&total)

	var records []database.InspectRecord
	query.Order("created_at desc").Offset((page - 1) * pageSize).Limit(pageSize).Find(&records)
	writeJSON(w, map[string]interface{}{
		"items":     records,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}

// buildFilteredConfig builds a config.Config from a filtered set of MetricConfig rows
func buildFilteredConfig(base *config.Config, selectedConfigs []database.MetricConfig) *config.Config {
	return buildRuntimeMetricConfig(base, nil, selectedConfigs)
}

func extractTemplateIDsFromPayload(raw any) []uint {
	switch v := raw.(type) {
	case nil:
		return nil
	case []uint:
		return v
	case []any:
		ids := make([]uint, 0, len(v))
		for _, item := range v {
			switch n := item.(type) {
			case float64:
				if n > 0 {
					ids = append(ids, uint(n))
				}
			case int:
				if n > 0 {
					ids = append(ids, uint(n))
				}
			}
		}
		return ids
	case string:
		return database.ParseTemplateIDs(v)
	default:
		return nil
	}
}

func extractTemplateIDFromPayload(raw any) *uint {
	switch v := raw.(type) {
	case nil:
		return nil
	case float64:
		if v <= 0 {
			return nil
		}
		id := uint(v)
		return &id
	case int:
		if v <= 0 {
			return nil
		}
		id := uint(v)
		return &id
	case uint:
		if v == 0 {
			return nil
		}
		id := v
		return &id
	default:
		return nil
	}
}

func (a *AdminAPI) handleBindMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	id, err := parseParentID(r.URL.Path)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	var req struct {
		MetricConfigIDs []uint `json:"metric_config_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "请求体格式错误")
		return
	}
	var ds database.DataSource
	if database.DB.First(&ds, id).Error != nil {
		writeError(w, 404, "数据源不存在")
		return
	}
	// Unbind all currently bound, then bind selected
	database.DB.Model(&database.MetricConfig{}).Where("datasource_id = ?", id).Update("datasource_id", nil)
	for _, cfgID := range req.MetricConfigIDs {
		database.DB.Model(&database.MetricConfig{}).Where("id = ?", cfgID).Update("datasource_id", id)
	}
	writeJSON(w, map[string]interface{}{"message": "指标绑定成功"})
}

func (a *AdminAPI) handleTemplates(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		if page < 1 {
			page = 1
		}
		if pageSize < 1 || pageSize > 200 {
			pageSize = 20
		}

		query := database.DB.Model(&database.InspectionTemplate{})
		if kw := r.URL.Query().Get("keyword"); kw != "" {
			query = query.Where("name LIKE ?", "%"+kw+"%")
		}

		var total int64
		query.Count(&total)

		var templates []database.InspectionTemplate
		query.Order("created_at desc").Offset((page - 1) * pageSize).Limit(pageSize).Find(&templates)

		type result struct {
			database.InspectionTemplate
			MetricCount int `json:"metric_count"`
		}
		var results []result
		for _, t := range templates {
			var count int64
			database.DB.Model(&database.InspectionTemplateMetric{}).Where("template_id = ?", t.ID).Count(&count)
			results = append(results, result{InspectionTemplate: t, MetricCount: int(count)})
		}
		writeJSON(w, map[string]interface{}{
			"items":     results,
			"total":     total,
			"page":      page,
			"page_size": pageSize,
		})
	case "POST":
		var req struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
			writeError(w, 400, "请提供模板名称")
			return
		}
		t := database.InspectionTemplate{Name: req.Name, Description: req.Description}
		database.DB.Create(&t)
		w.WriteHeader(201)
		writeJSON(w, t)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleAllTemplates(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var templates []database.InspectionTemplate
	database.DB.Order("created_at desc").Find(&templates)
	type result struct {
		database.InspectionTemplate
		MetricCount int `json:"metric_count"`
	}
	var results []result
	for _, t := range templates {
		var count int64
		database.DB.Model(&database.InspectionTemplateMetric{}).Where("template_id = ?", t.ID).Count(&count)
		results = append(results, result{InspectionTemplate: t, MetricCount: int(count)})
	}
	writeJSON(w, results)
}

func (a *AdminAPI) handleInitTemplates(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	if err := database.InitializeTemplatesFromMetricTypes(); err != nil {
		writeError(w, 500, fmt.Sprintf("初始化模板失败: %v", err))
		return
	}
	writeJSON(w, map[string]interface{}{
		"success": true,
		"message": "模板初始化完成",
	})
}

func (a *AdminAPI) handleTemplateByID(w http.ResponseWriter, r *http.Request) {
	// Handle sub-routes like /templates/:id/metrics
	if strings.HasSuffix(r.URL.Path, "/metrics") {
		a.handleTemplateMetrics(w, r)
		return
	}
	if strings.Contains(r.URL.Path, "/metrics/") && strings.HasSuffix(r.URL.Path, "/override") {
		a.handleTemplateMetricOverride(w, r)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/inspect") {
		a.handleTemplateInspect(w, r)
		return
	}

	id, err := getLastPathID(r.URL.Path)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	switch r.Method {
	case "GET":
		var t database.InspectionTemplate
		if database.DB.First(&t, id).Error != nil {
			writeError(w, 404, "模板不存在")
			return
		}
		// Get metric config IDs
		var links []database.InspectionTemplateMetric
		database.DB.Where("template_id = ?", id).Find(&links)
		configIDs := make([]uint, len(links))
		for i, l := range links {
			configIDs[i] = l.MetricConfigID
		}
		// Get full configs
		var configs []database.MetricConfig
		if len(configIDs) > 0 {
			database.DB.Where("id IN ?", configIDs).Find(&configs)
		}
		writeJSON(w, map[string]interface{}{
			"template": t,
			"configs":  configs,
		})
	case "PUT":
		var t database.InspectionTemplate
		if database.DB.First(&t, id).Error != nil {
			writeError(w, 404, "模板不存在")
			return
		}
		var upd database.InspectionTemplate
		if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		upd.ID = t.ID
		upd.CreatedAt = t.CreatedAt
		database.DB.Save(&upd)
		writeJSON(w, upd)
	case "DELETE":
		database.DB.Where("template_id = ?", id).Delete(&database.InspectionTemplateMetric{})
		database.DB.Delete(&database.InspectionTemplate{}, id)
		w.WriteHeader(204)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleTemplateMetrics(w http.ResponseWriter, r *http.Request) {
	id, err := parseParentID(r.URL.Path)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	var t database.InspectionTemplate
	if database.DB.First(&t, id).Error != nil {
		writeError(w, 404, "模板不存在")
		return
	}
	switch r.Method {
	case "GET":
		var links []database.InspectionTemplateMetric
		database.DB.Where("template_id = ?", id).Find(&links)
		configIDs := make([]uint, len(links))
		for i, l := range links {
			configIDs[i] = l.MetricConfigID
		}
		configs := []database.MetricConfig{}
		if len(configIDs) > 0 {
			database.DB.Where("id IN ?", configIDs).Find(&configs)
		}
		// Merge overrides
		for i := range configs {
			var override database.TemplateMetricOverride
			if database.DB.Where("template_id = ? AND metric_config_id = ?", id, configs[i].ID).First(&override).Error == nil {
				override.Apply(&configs[i])
			}
		}
		writeJSON(w, configs)
	case "POST":
		var req struct {
			MetricConfigIDs []uint `json:"metric_config_ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		// Replace all metrics for this template
		database.DB.Where("template_id = ?", id).Delete(&database.InspectionTemplateMetric{})
		for _, cfgID := range req.MetricConfigIDs {
			database.DB.Create(&database.InspectionTemplateMetric{TemplateID: id, MetricConfigID: cfgID})
		}
		writeJSON(w, map[string]interface{}{"message": "模板指标已更新", "count": len(req.MetricConfigIDs)})
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleTemplateMetricOverride(w http.ResponseWriter, r *http.Request) {
	if r.Method != "PUT" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	// Path: /api/promai/templates/{templateId}/metrics/{configId}/override
	parts := strings.Split(strings.TrimSuffix(strings.TrimSuffix(r.URL.Path, "/override"), "/"), "/")
	if len(parts) < 7 {
		writeError(w, 400, "路径格式错误")
		return
	}
	tmplID, err := strconv.ParseUint(parts[4], 10, 64)
	if err != nil {
		writeError(w, 400, "模板ID格式错误")
		return
	}
	configID, err := strconv.ParseUint(parts[6], 10, 64)
	if err != nil {
		writeError(w, 400, "指标配置ID格式错误")
		return
	}

	var req struct {
		Query           string  `json:"query"`
		Threshold       float64 `json:"threshold"`
		ThresholdType   string  `json:"threshold_type"`
		ThresholdStatus string  `json:"threshold_status"`
		Unit            string  `json:"unit"`
		LabelsJSON      string  `json:"labels_json"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "请求体格式错误")
		return
	}

	var override database.TemplateMetricOverride
	result := database.DB.Where("template_id = ? AND metric_config_id = ?", uint(tmplID), uint(configID)).First(&override)
	override.TemplateID = uint(tmplID)
	override.MetricConfigID = uint(configID)
	override.Query = req.Query
	override.Threshold = req.Threshold
	override.ThresholdType = req.ThresholdType
	override.ThresholdStatus = req.ThresholdStatus
	override.Unit = req.Unit
	override.LabelsJSON = req.LabelsJSON

	if result.Error != nil {
		database.DB.Create(&override)
	} else {
		database.DB.Save(&override)
	}

	writeJSON(w, map[string]interface{}{"message": "模板指标覆盖已保存"})
}

func (a *AdminAPI) handleTemplateInspect(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	id, err := parseParentID(r.URL.Path)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	var t database.InspectionTemplate
	if database.DB.First(&t, id).Error != nil {
		writeError(w, 404, "模板不存在")
		return
	}
	var req struct {
		DatasourceID  uint   `json:"datasource_id"`
		DatasourceURL string `json:"datasource_url"`
		WechatBotKey  string `json:"wechat_bot_key"`
		ToUser        string `json:"touser"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "请求体格式错误")
		return
	}

	// Get metric configs from template
	var links []database.InspectionTemplateMetric
	database.DB.Where("template_id = ?", id).Find(&links)
	if len(links) == 0 {
		writeError(w, 400, "模板中没有指标配置")
		return
	}
	configIDs := make([]uint, len(links))
	for i, l := range links {
		configIDs[i] = l.MetricConfigID
	}
	var selectedConfigs []database.MetricConfig
	database.DB.Where("id IN ?", configIDs).Find(&selectedConfigs)
	if len(selectedConfigs) == 0 {
		writeError(w, 400, "模板中无有效指标")
		return
	}

	// Apply template metric overrides
	for i := range selectedConfigs {
		var override database.TemplateMetricOverride
		if database.DB.Where("template_id = ? AND metric_config_id = ?", id, selectedConfigs[i].ID).First(&override).Error == nil {
			override.Apply(&selectedConfigs[i])
		}
	}

	ds, promURL, promUser, promPass := resolveDatasourceConnection(a.config, req.DatasourceID, req.DatasourceURL)

	client, err := prometheus.NewClient(promURL, promUser, promPass)
	if err != nil {
		writeError(w, 500, fmt.Sprintf("创建Prometheus客户端失败: %v", err))
		return
	}

	// 检查连通性，不可用则立即终止
	hcCtx, hcCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := client.HealthCheck(hcCtx); err != nil {
		hcCancel()
		writeError(w, 503, fmt.Sprintf("数据源 %s 不可用: %v", promURL, err))
		return
	}
	hcCancel()

	activeConfig := buildRuntimeMetricConfig(a.config, ds, selectedConfigs)
	dataCollector := metrics.NewCollectorWithURL(client.API, activeConfig, promURL)
	data, err := dataCollector.CollectMetrics()
	if err != nil {
		writeError(w, 500, fmt.Sprintf("收集指标失败: %v", err))
		return
	}
	data.Datasource = promURL

	reportPath, err := report.GenerateReport(*data)
	if err != nil {
		writeError(w, 500, fmt.Sprintf("生成报告失败: %v", err))
		return
	}
	saveReportRecord(data, reportPath)

	writeJSON(w, map[string]interface{}{
		"success": true,
		"report":  reportPath,
		"url":     "/api/promai/reports/" + filepath.Base(reportPath),
	})
}

func (a *AdminAPI) handleTestNotification(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, 400, "读取请求体失败")
		return
	}

	var req struct {
		ID uint `json:"id"`
	}
	var nc database.NotificationChannel
	if json.Unmarshal(body, &req); req.ID > 0 {
		if database.DB.First(&nc, req.ID).Error != nil {
			writeError(w, 404, "通知渠道不存在")
			return
		}
	} else {
		if err := json.Unmarshal(body, &nc); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
	}

	testSummary := notify.AlertSummary{
		TotalMetrics:   3,
		TotalAlerts:    1,
		CriticalAlerts: 0,
		WarningAlerts:  1,
		NormalMetrics:  2,
	}

	var sendErr error
	switch nc.ChannelType {
	case "dingtalk":
		var cfg notify.DingtalkConfig
		if err := json.Unmarshal([]byte(nc.ConfigJSON), &cfg); err != nil {
			writeError(w, 400, fmt.Sprintf("解析钉钉通知配置失败: %v", err))
			return
		}
		cfg.Enabled = true
		sendErr = notify.SendDingtalk(cfg, "", "PromAI", "测试数据源", testSummary)
	case "email":
		var cfg notify.EmailConfig
		if err := json.Unmarshal([]byte(nc.ConfigJSON), &cfg); err != nil {
			writeError(w, 400, fmt.Sprintf("解析邮件通知配置失败: %v", err))
			return
		}
		cfg.Enabled = true
		sendErr = notify.SendEmail(cfg, "", "PromAI", "测试数据源", testSummary)
	case "wechat_work":
		var cfg notify.WeChatWorkConfig
		if err := json.Unmarshal([]byte(nc.ConfigJSON), &cfg); err != nil {
			writeError(w, 400, fmt.Sprintf("解析企业微信通知配置失败: %v", err))
			return
		}
		cfg.Enabled = true
		sendErr = notify.SendWeChatWork(cfg, "", "PromAI", "测试数据源", testSummary)
	case "wechat_app":
		var cfg notify.WeChatAppConfig
		if err := json.Unmarshal([]byte(nc.ConfigJSON), &cfg); err != nil {
			writeError(w, 400, fmt.Sprintf("解析企业微信应用配置失败: %v", err))
			return
		}
		cfg.Enabled = true
		sendErr = notify.SendWeChatApp(cfg, "", "PromAI", "测试数据源", testSummary)
	case "feishu":
		var cfg notify.FeishuConfig
		if err := json.Unmarshal([]byte(nc.ConfigJSON), &cfg); err != nil {
			writeError(w, 400, fmt.Sprintf("解析飞书通知配置失败: %v", err))
			return
		}
		cfg.Enabled = true
		sendErr = notify.SendFeishu(cfg, "", "PromAI", "测试数据源", testSummary)
	case "webhook":
		// 万能 Webhook 无需额外测试，只做连通性检测
		writeJSON(w, map[string]string{"message": "测试通知已发送（webhook 通道无内置测试消息）"})
		return
	default:
		writeError(w, 400, fmt.Sprintf("不支持的通知渠道: %s", nc.ChannelType))
		return
	}
	if sendErr != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("测试通知发送失败: %v", sendErr))
		return
	}

	writeJSON(w, map[string]string{"message": "测试通知已发送"})
}

// handleTemplatePreview 用给定的 MessageTemplate + mock 数据渲染预览
//
// Request: { "template": {...}, "resolved": false, "mock_count": 10 }
// Response: { "title": "...", "markdown": "...", "html": "...", "plain": "...", "bytes": 1234, "errors": [...] }
func (a *AdminAPI) handleTemplatePreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var req struct {
		Template  *notifier.MessageTemplate `json:"template,omitempty"`
		Resolved  bool                      `json:"resolved,omitempty"`
		MockCount int                       `json:"mock_count,omitempty"` // 0 = 默认 3 条
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "请求体格式错误: "+err.Error())
		return
	}
	if req.MockCount > 500 {
		req.MockCount = 500 // 防止预览生成太多消耗内存
	}
	n := notifier.New()
	result := n.RenderPreview(req.Template, req.Resolved, req.MockCount)
	writeJSON(w, result)
}

func (a *AdminAPI) handleTestDatasource(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	id, err := parseParentID(r.URL.Path)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	var ds database.DataSource
	if database.DB.First(&ds, id).Error != nil {
		writeError(w, 404, "数据源不存在")
		return
	}
	client, err := prometheus.NewClient(ds.URL, ds.Username, ds.Password)
	if err != nil {
		writeJSON(w, map[string]interface{}{
			"success": false,
			"message": fmt.Sprintf("创建客户端失败: %v", err),
		})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.HealthCheck(ctx); err != nil {
		now := time.Now()
		database.DB.Model(&ds).Updates(map[string]interface{}{
			"connection_status":     "unknown",
			"connection_checked_at": &now,
		})
		invalidateDSCache()
		writeJSON(w, map[string]interface{}{
			"success": false,
			"message": fmt.Sprintf("连接失败: %v", err),
		})
		return
	}
	now := time.Now()
	database.DB.Model(&ds).Updates(map[string]interface{}{
		"connection_status":     "online",
		"connection_checked_at": &now,
	})
	invalidateDSCache()
	writeJSON(w, map[string]interface{}{
		"success": true,
		"message": "连接成功",
	})
}

func (a *AdminAPI) handleDashboardStats(w http.ResponseWriter, r *http.Request) {
	var dsCount, cronCount, reportCount, notifCount int64
	database.DB.Model(&database.DataSource{}).Count(&dsCount)
	database.DB.Model(&database.CronJob{}).Count(&cronCount)
	database.DB.Model(&database.ReportRecord{}).Count(&reportCount)
	database.DB.Model(&database.NotificationChannel{}).Count(&notifCount)

	var recentReports []database.ReportRecord
	database.DB.Order("created_at desc").Limit(5).Find(&recentReports)

	writeJSON(w, map[string]interface{}{
		"total_datasources":   dsCount,
		"total_cronjobs":      cronCount,
		"total_reports":       reportCount,
		"total_notifications": notifCount,
		"recent_reports":      recentReports,
	})
}

func (a *AdminAPI) getDatasourceMetricConfigs(ds database.DataSource) []database.MetricConfig {
	database.NormalizeDataSourceTemplateFields(&ds)
	configs, err := loadEffectiveMetricConfigs(&ds)
	if err != nil {
		log.Printf("[Admin] 加载数据源 %s 指标失败: %v", ds.Name, err)
		return nil
	}
	return configs
}

func (a *AdminAPI) handleDashboardHealth(w http.ResponseWriter, r *http.Request) {
	dsIDStr := r.URL.Query().Get("datasource_id")

	if cached, hit := getHealthCache(dsIDStr); hit {
		w.Header().Set("X-Cache", "HIT")
		writeJSON(w, cached)
		return
	}
	w.Header().Set("X-Cache", "MISS")

	var datasources []database.DataSource
	q := database.DB.Order("is_default desc, name asc")
	if dsIDStr != "" {
		q = q.Where("id = ?", dsIDStr)
	}
	q.Find(&datasources)

	type TypeSummaryItem struct {
		TypeName      string `json:"type_name"`
		TotalMetrics  int    `json:"total_metrics"`
		CriticalCount int    `json:"critical_count"`
		WarningCount  int    `json:"warning_count"`
		NormalCount   int    `json:"normal_count"`
		Alerts        int    `json:"alerts"`
	}
	type HealthMetric struct {
		MetricName    string            `json:"metric_name"`
		TypeName      string            `json:"type_name"`
		Status        string            `json:"status"`
		Value         float64           `json:"value"`
		Unit          string            `json:"unit"`
		Threshold     float64           `json:"threshold"`
		ThresholdType string            `json:"threshold_type"`
		Labels        map[string]string `json:"labels"`
	}
	type DatasourceHealth struct {
		Datasource    database.DataSource `json:"datasource"`
		TotalMetrics  int                 `json:"total_metrics"`
		Alerts        int                 `json:"alerts"`
		CriticalCount int                 `json:"critical_count"`
		WarningCount  int                 `json:"warning_count"`
		NormalCount   int                 `json:"normal_count"`
		HealthScore   float64             `json:"health_score"`
		LastReportAt  *time.Time          `json:"last_report_at"`
		LastReportURL string              `json:"last_report_url"`
		Metrics       []HealthMetric      `json:"metrics"`
		TypeSummaries []TypeSummaryItem   `json:"type_summaries"`
	}

	var results []DatasourceHealth

	urls := make([]string, len(datasources))
	for i, ds := range datasources {
		urls[i] = ds.URL
	}
	var latestRecords []database.ReportRecord
	database.DB.Where("datasource_name IN ?", urls).Order("created_at desc").Find(&latestRecords)
	reportMap := make(map[string]database.ReportRecord, len(datasources))
	for _, r := range latestRecords {
		if _, ok := reportMap[r.DatasourceName]; !ok {
			reportMap[r.DatasourceName] = r
		}
	}

	for _, ds := range datasources {
		lastReport := reportMap[ds.URL]

		snapshot := getLatestReport(ds.URL)
		if snapshot == nil {
			lastReportURL := ""
			if lastReport.ID > 0 && lastReport.FilePath != "" {
				lastReportURL = "/api/promai/reports/" + filepath.Base(lastReport.FilePath)
			}
			results = append(results, DatasourceHealth{
				Datasource: ds,
				Metrics:    []HealthMetric{},
				LastReportAt: func() *time.Time {
					if lastReport.ID > 0 {
						return &lastReport.CreatedAt
					}
					return nil
				}(),
				LastReportURL: lastReportURL,
				TypeSummaries: []TypeSummaryItem{},
			})
			continue
		}

		typeMetrics := make(map[string]*TypeSummaryItem)
		typeOrder := make([]string, 0)
		var metrics []HealthMetric
		alerts := 0
		for _, m := range snapshot.Metrics {
			if m.Status == "critical" || m.Status == "warning" {
				alerts++
			}
			metrics = append(metrics, HealthMetric{
				MetricName:    m.MetricName,
				TypeName:      m.TypeName,
				Status:        m.Status,
				Value:         m.Value,
				Unit:          m.Unit,
				Threshold:     m.Threshold,
				ThresholdType: m.ThresholdType,
				Labels:        m.Labels,
			})

			if _, ok := typeMetrics[m.TypeName]; !ok {
				typeMetrics[m.TypeName] = &TypeSummaryItem{TypeName: m.TypeName}
				typeOrder = append(typeOrder, m.TypeName)
			}
			item := typeMetrics[m.TypeName]
			item.TotalMetrics++
			switch m.Status {
			case "critical":
				item.CriticalCount++
				item.Alerts++
			case "warning":
				item.WarningCount++
				item.Alerts++
			default:
				item.NormalCount++
			}
		}
		typeSummaries := make([]TypeSummaryItem, 0, len(typeOrder))
		for _, tn := range typeOrder {
			typeSummaries = append(typeSummaries, *typeMetrics[tn])
		}

		healthScore := 100.0
		if snapshot.TotalMetrics > 0 {
			healthScore = float64(snapshot.TotalMetrics-alerts) / float64(snapshot.TotalMetrics) * 100
		}

		lastReportURL := ""
		if lastReport.ID > 0 && lastReport.FilePath != "" {
			lastReportURL = "/api/promai/reports/" + filepath.Base(lastReport.FilePath)
		}
		results = append(results, DatasourceHealth{
			Datasource:    ds,
			TotalMetrics:  snapshot.TotalMetrics,
			Alerts:        alerts,
			CriticalCount: snapshot.CriticalCount,
			WarningCount:  snapshot.WarningCount,
			NormalCount:   snapshot.TotalMetrics - alerts,
			HealthScore:   healthScore,
			LastReportAt: func() *time.Time {
				if lastReport.ID > 0 {
					return &lastReport.CreatedAt
				}
				return nil
			}(),
			LastReportURL: lastReportURL,
			Metrics:       metrics,
			TypeSummaries: typeSummaries,
		})
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Datasource.Name < results[j].Datasource.Name
	})

	var totalAll, alertAll, criticalAll, warningAll int
	for _, r := range results {
		totalAll += r.TotalMetrics
		alertAll += r.Alerts
		criticalAll += r.CriticalCount
		warningAll += r.WarningCount
	}
	overallHealth := 100.0
	if totalAll > 0 {
		overallHealth = float64(totalAll-alertAll) / float64(totalAll) * 100
	}

	// Health score distribution
	buckets := []int{0, 0, 0, 0, 0}
	for _, r := range results {
		switch {
		case r.HealthScore >= 90:
			buckets[4]++
		case r.HealthScore >= 80:
			buckets[3]++
		case r.HealthScore >= 70:
			buckets[2]++
		case r.HealthScore >= 60:
			buckets[1]++
		default:
			buckets[0]++
		}
	}
	totalDS := len(results)
	healthDistribution := []map[string]interface{}{
		{"range": "0-60", "count": buckets[0], "pct": safePct(buckets[0], totalDS)},
		{"range": "60-70", "count": buckets[1], "pct": safePct(buckets[1], totalDS)},
		{"range": "70-80", "count": buckets[2], "pct": safePct(buckets[2], totalDS)},
		{"range": "80-90", "count": buckets[3], "pct": safePct(buckets[3], totalDS)},
		{"range": "90-100", "count": buckets[4], "pct": safePct(buckets[4], totalDS)},
	}

	// Type-level alert aggregation across all datasources
	typeAlertMap := make(map[string]*TypeSummaryItem)
	typeAlertOrder := make([]string, 0)
	for _, r := range results {
		for _, s := range r.TypeSummaries {
			if s.Alerts == 0 {
				continue
			}
			if _, ok := typeAlertMap[s.TypeName]; !ok {
				typeAlertMap[s.TypeName] = &TypeSummaryItem{TypeName: s.TypeName}
				typeAlertOrder = append(typeAlertOrder, s.TypeName)
			}
			ta := typeAlertMap[s.TypeName]
			ta.TotalMetrics += s.TotalMetrics
			ta.CriticalCount += s.CriticalCount
			ta.WarningCount += s.WarningCount
			ta.Alerts += s.Alerts
			ta.NormalCount += s.NormalCount
		}
	}
	typeAlerts := make([]TypeSummaryItem, 0, len(typeAlertOrder))
	for _, tn := range typeAlertOrder {
		typeAlerts = append(typeAlerts, *typeAlertMap[tn])
	}
	sort.Slice(typeAlerts, func(i, j int) bool {
		return typeAlerts[i].Alerts > typeAlerts[j].Alerts
	})

	resp := map[string]interface{}{
		"datasources":         results,
		"overall_health":      overallHealth,
		"total_metrics":       totalAll,
		"total_alerts":        alertAll,
		"critical_total":      criticalAll,
		"warning_total":       warningAll,
		"normal_total":        totalAll - alertAll,
		"health_distribution": healthDistribution,
		"type_alerts":         typeAlerts,
		"total_datasources":   totalDS,
	}
	setHealthCache(dsIDStr, resp)
	writeJSON(w, resp)
}

func (a *AdminAPI) handleDashboardHealthTrend(w http.ResponseWriter, r *http.Request) {
	daysStr := r.URL.Query().Get("days")
	days := 14
	if d, err := strconv.Atoi(daysStr); err == nil && d > 0 && d <= 90 {
		days = d
	}

	since := time.Now().AddDate(0, 0, -days)

	type DailyTrend struct {
		Date         string `json:"date"`
		TotalMetrics int    `json:"total_metrics"`
		Critical     int    `json:"critical"`
		Warning      int    `json:"warning"`
		Alerts       int    `json:"alerts"`
	}

	var records []database.ReportRecord
	database.DB.Where("created_at >= ?", since).Order("created_at asc").Find(&records)

	dailyMap := make(map[string]*DailyTrend)
	dateKeys := make([]string, 0)

	for _, rec := range records {
		date := rec.CreatedAt.Format("2006-01-02")
		if _, ok := dailyMap[date]; !ok {
			dailyMap[date] = &DailyTrend{Date: date}
			dateKeys = append(dateKeys, date)
		}
		d := dailyMap[date]
		d.TotalMetrics += rec.TotalMetrics
		d.Critical += rec.CriticalCount
		d.Warning += rec.WarningCount
		d.Alerts += rec.AlertCount
	}

	trend := make([]DailyTrend, 0, len(dateKeys))
	for _, k := range dateKeys {
		trend = append(trend, *dailyMap[k])
	}

	writeJSON(w, map[string]interface{}{
		"trend": trend,
	})
}

func getFileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func countMetrics(data *report.ReportData) int {
	count := 0
	for _, group := range data.MetricGroups {
		for _, metrics := range group.MetricsByName {
			count += len(metrics)
		}
	}
	return count
}

func countAlerts(data *report.ReportData) int {
	return countCritical(data) + countWarning(data)
}

func countCritical(data *report.ReportData) int {
	count := 0
	for _, group := range data.MetricGroups {
		for _, metrics := range group.MetricsByName {
			for _, m := range metrics {
				if m.Status == "critical" {
					count++
				}
			}
		}
	}
	return count
}

func countWarning(data *report.ReportData) int {
	count := 0
	for _, group := range data.MetricGroups {
		for _, metrics := range group.MetricsByName {
			for _, m := range metrics {
				if m.Status == "warning" {
					count++
				}
			}
		}
	}
	return count
}

// ---- Sync Source Handlers ----

func (a *AdminAPI) handleSyncSources(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		var list []database.SyncSource
		database.DB.Order("created_at desc").Find(&list)
		for i := range list {
			list[i].AuthPassword = ""
			list[i].AuthToken = ""
		}
		writeJSON(w, list)
	case "POST":
		var s database.SyncSource
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		if s.Name == "" || s.URL == "" || s.NameField == "" {
			writeError(w, 400, "名称、URL、名称字段不能为空")
			return
		}
		if s.Method == "" {
			s.Method = "GET"
		}
		if s.AuthType == "" {
			s.AuthType = "none"
		}
		database.DB.Create(&s)
		a.scheduleSyncSource(&s)
		s.AuthPassword = ""
		s.AuthToken = ""
		writeJSON(w, s)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleSyncSourceByID(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/promai/sync-sources/")
	// Check for sub-routes
	if strings.HasSuffix(path, "/sync") {
		idStr := strings.TrimSuffix(path, "/sync")
		id, err := strconv.ParseUint(strings.Trim(idStr, "/"), 10, 64)
		if err != nil {
			writeError(w, 400, "无效的ID")
			return
		}
		a.handleSyncSourceTrigger(w, r, uint(id))
		return
	}
	if strings.HasSuffix(path, "/logs") {
		idStr := strings.TrimSuffix(path, "/logs")
		id, err := strconv.ParseUint(strings.Trim(idStr, "/"), 10, 64)
		if err != nil {
			writeError(w, 400, "无效的ID")
			return
		}
		a.handleSyncSourceLogs(w, r, uint(id))
		return
	}
	id, err := strconv.ParseUint(strings.Trim(path, "/"), 10, 64)
	if err != nil {
		writeError(w, 400, "无效的ID")
		return
	}
	switch r.Method {
	case "GET":
		var s database.SyncSource
		if database.DB.First(&s, id).Error != nil {
			writeError(w, 404, "同步源不存在")
			return
		}
		s.AuthPassword = ""
		s.AuthToken = ""
		writeJSON(w, s)
	case "PUT":
		var s database.SyncSource
		if database.DB.First(&s, id).Error != nil {
			writeError(w, 404, "同步源不存在")
			return
		}
		old := s
		var upd map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		delete(upd, "id")
		delete(upd, "created_at")
		delete(upd, "updated_at")
		if pw, ok := upd["auth_password"]; ok {
			if pw == nil {
				delete(upd, "auth_password")
			} else if s, ok := pw.(string); ok && s == "" {
				delete(upd, "auth_password")
			}
		}
		if tok, ok := upd["auth_token"]; ok {
			if tok == nil {
				delete(upd, "auth_token")
			} else if s, ok := tok.(string); ok && s == "" {
				delete(upd, "auth_token")
			}
		}
		database.DB.Model(&s).Updates(upd)
		a.rescheduleSyncSource(&old, &s)
		s.AuthPassword = ""
		s.AuthToken = ""
		writeJSON(w, s)
	case "DELETE":
		var s database.SyncSource
		if database.DB.First(&s, id).Error != nil {
			writeError(w, 404, "同步源不存在")
			return
		}
		a.removeSyncCron(s.ID)
		database.DB.Delete(&s)
		w.WriteHeader(204)
	default:
		writeError(w, 405, "不支持的请求方法")
	}
}

func (a *AdminAPI) handleSyncSourceTrigger(w http.ResponseWriter, r *http.Request, id uint) {
	if r.Method != "POST" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var s database.SyncSource
	if database.DB.First(&s, id).Error != nil {
		writeError(w, 404, "同步源不存在")
		return
	}
	go a.executeSync(&s)
	writeJSON(w, map[string]string{"message": "同步任务已启动"})
}

func (a *AdminAPI) handleSyncSourceLogs(w http.ResponseWriter, r *http.Request, id uint) {
	if r.Method != "GET" {
		writeError(w, 405, "不支持的请求方法")
		return
	}
	var logs []database.SyncLog
	database.DB.Where("sync_source_id = ?", id).Order("created_at desc").Limit(50).Find(&logs)
	writeJSON(w, logs)
}

func (a *AdminAPI) executeSync(s *database.SyncSource) {
	log.Printf("[Sync] 开始同步: %s", s.Name)
	start := time.Now()

	// Build request with 30s timeout context
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, s.Method, s.URL, nil)
	if err != nil {
		a.recordSyncLog(s.ID, "failed", fmt.Sprintf("创建请求失败: %v", err), 0, 0, 0, 0)
		return
	}

	// Custom headers (support -H 'Key: Value' lines or JSON)
	if s.Headers != "" {
		headers := map[string]string{}
		if err := json.Unmarshal([]byte(s.Headers), &headers); err != nil {
			// Parse -H format: one -H 'Key: Value' per line
			for _, line := range strings.Split(s.Headers, "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				// Strip optional -H prefix and quotes
				line = strings.TrimPrefix(line, "-H")
				line = strings.TrimSpace(line)
				line = strings.Trim(line, "'\"")
				if k, v, ok := strings.Cut(line, ":"); ok {
					headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
	}

	// Request body
	if s.Body != "" && (s.Method == "POST" || s.Method == "PUT" || s.Method == "PATCH") {
		req.Body = io.NopCloser(strings.NewReader(s.Body))
		req.ContentLength = int64(len(s.Body))
	}

	// Auth
	switch s.AuthType {
	case "basic":
		req.SetBasicAuth(s.AuthUsername, s.AuthPassword)
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+s.AuthToken)
	}

	// Set default headers
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}

	// Execute
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		a.recordSyncLog(s.ID, "failed", fmt.Sprintf("请求失败: %v", err), 0, 0, 0, 0)
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		a.recordSyncLog(s.ID, "failed", fmt.Sprintf("读取响应失败: %v", err), 0, 0, 0, 0)
		return
	}

	if resp.StatusCode >= 400 {
		a.recordSyncLog(s.ID, "failed", fmt.Sprintf("请求返回错误状态 %d: %s", resp.StatusCode, string(body)), 0, 0, 0, 0)
		return
	}

	// Parse JSON
	var data interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		snippet := string(body)
		if len(snippet) > 500 {
			snippet = snippet[:500]
		}
		a.recordSyncLog(s.ID, "failed", fmt.Sprintf("JSON解析失败: %v\n响应体: %s", err, snippet), 0, 0, 0, 0)
		return
	}

	// Extract data array
	items := a.extractJSONPath(data, s.DataPath)
	itemsArr, ok := items.([]interface{})
	if !ok {
		// Try treating the whole response as an array
		if arr, ok2 := data.([]interface{}); ok2 {
			itemsArr = arr
		} else {
			a.recordSyncLog(s.ID, "failed", "响应数据不是数组，请检查 data_path 配置", 0, 0, 0, 0)
			return
		}
	}

	total := len(itemsArr)
	created := 0
	updated := 0
	errCount := 0
	errMsgs := []string{}

	for _, item := range itemsArr {
		obj, ok := item.(map[string]interface{})
		if !ok {
			errCount++
			continue
		}
		name := fmt.Sprintf("%v", obj[s.NameField])
		if name == "" || name == "<nil>" {
			errCount++
			errMsgs = append(errMsgs, fmt.Sprintf("缺少名称字段 '%s'", s.NameField))
			continue
		}
		url := ""
		if s.URLTemplate != "" {
			url = s.URLTemplate
			for k, v := range obj {
				url = strings.ReplaceAll(url, "{"+k+"}", fmt.Sprintf("%v", v))
			}
		} else if s.URLField != "" {
			url = fmt.Sprintf("%v", obj[s.URLField])
		}
		// Find or create datasource
		var existing database.DataSource
		result := database.DB.Where("name = ?", name).First(&existing)
		if result.Error == nil {
			existing.URL = url
			database.DB.Save(&existing)
			updated++
		} else {
			ds := database.DataSource{
				Name: name,
				URL:  url,
			}
			database.DB.Create(&ds)
			created++
		}
	}

	status := "success"
	if created+updated == 0 {
		status = "failed"
	} else if errCount > 0 {
		status = "partial"
	}

	msg := fmt.Sprintf("同步完成: 总 %d 项, 新增 %d, 更新 %d, 失败 %d", total, created, updated, errCount)
	if len(errMsgs) > 0 {
		msg += "; " + strings.Join(errMsgs, "; ")
	}
	elapsed := time.Since(start)
	log.Printf("[Sync] %s (%v)", msg, elapsed)
	a.recordSyncLog(s.ID, status, msg, total, created, updated, errCount)
}

func (a *AdminAPI) extractJSONPath(data interface{}, path string) interface{} {
	if path == "" {
		return data
	}
	parts := strings.Split(path, ".")
	current := data
	for _, part := range parts {
		obj, ok := current.(map[string]interface{})
		if !ok {
			return nil
		}
		current = obj[part]
		if current == nil {
			return nil
		}
	}
	return current
}

func (a *AdminAPI) recordSyncLog(syncSourceID uint, status, message string, total, created, updated, errCount int) {
	log := database.SyncLog{
		SyncSourceID: syncSourceID,
		Status:       status,
		Message:      message,
		TotalItems:   total,
		CreatedItems: created,
		UpdatedItems: updated,
		ErrorItems:   errCount,
	}
	database.DB.Create(&log)

	// Update sync source updated_at
	database.DB.Model(&database.SyncSource{}).Where("id = ?", syncSourceID).Update("updated_at", time.Now())
}

func (a *AdminAPI) reloadSyncCron() {
	a.syncCronJobsMu.Lock()
	a.syncCronJobs = make(map[uint]cron.EntryID)
	a.syncCronJobsMu.Unlock()
	var syncSources []database.SyncSource
	database.DB.Where("enabled = ?", true).Find(&syncSources)
	for i := range syncSources {
		a.scheduleSyncSource(&syncSources[i])
	}
}

func (a *AdminAPI) scheduleSyncSource(s *database.SyncSource) {
	if s.CronExpr == "" || !s.Enabled {
		return
	}
	if globalScheduler == nil {
		return
	}
	a.syncCronJobsMu.Lock()
	id, ok := a.syncCronJobs[s.ID]
	if ok {
		globalScheduler.Remove(id)
		delete(a.syncCronJobs, s.ID)
	}
	a.syncCronJobsMu.Unlock()

	sourceID := s.ID
	entryID, err := globalScheduler.AddFunc(s.CronExpr, func() {
		var src database.SyncSource
		if database.DB.First(&src, sourceID).Error != nil {
			return
		}
		a.executeSync(&src)
	})
	if err != nil {
		log.Printf("[Sync] 调度同步源 %s 失败: %v", s.Name, err)
		return
	}
	a.syncCronJobsMu.Lock()
	a.syncCronJobs[s.ID] = entryID
	a.syncCronJobsMu.Unlock()
	log.Printf("[Sync] 已调度同步源: %s (%s)", s.Name, s.CronExpr)
}

func (a *AdminAPI) rescheduleSyncSource(old, new *database.SyncSource) {
	if new == nil {
		return
	}
	if old == nil {
		a.scheduleSyncSource(new)
		return
	}
	if old.CronExpr != new.CronExpr || old.Enabled != new.Enabled {
		a.removeSyncCron(old.ID)
		a.scheduleSyncSource(new)
	}
}

func (a *AdminAPI) removeSyncCron(id uint) {
	a.syncCronJobsMu.Lock()
	defer a.syncCronJobsMu.Unlock()
	if entryID, ok := a.syncCronJobs[id]; ok {
		if globalScheduler != nil {
			globalScheduler.Remove(entryID)
		}
		delete(a.syncCronJobs, id)
	}
}

func getReportStatus(data *report.ReportData) string {
	for _, group := range data.MetricGroups {
		for _, metrics := range group.MetricsByName {
			for _, m := range metrics {
				if m.Status == "critical" {
					return "danger"
				}
			}
		}
	}
	if countWarning(data) > 0 {
		return "warning"
	}
	return "success"
}

func safePct(n, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(n) / float64(total) * 100
}

func maskNotificationConfig(channelType, rawJSON string) string {
	if rawJSON == "" {
		return rawJSON
	}
	// 用 map 解析以保留所有未知字段（特别是 alerting 模板的 template 子键）
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(rawJSON), &m); err != nil || m == nil {
		return rawJSON
	}
	// 按渠道类型遮蔽敏感字段
	switch channelType {
	case "dingtalk":
		if v, ok := m["secret"].(string); ok && v != "" {
			m["secret"] = "********"
		}
	case "email":
		if v, ok := m["password"].(string); ok && v != "" {
			m["password"] = "********"
		}
	case "wechat_app":
		if v, ok := m["secret"].(string); ok && v != "" {
			m["secret"] = "********"
		}
	case "feishu":
		if v, ok := m["secret"].(string); ok && v != "" {
			m["secret"] = "********"
		}
	case "wechat_work":
		// 企业微信机器人 webhook 里含 key，可选 mask；但很多用户依赖明文识别，先不动
	case "webhook":
		// HTTP webhook 一般明文
	}
	if b, err := json.Marshal(m); err == nil {
		return string(b)
	}
	return rawJSON
}

func restoreSensitiveFields(channelType, oldJSON, newJSON string) string {
	if oldJSON == "" || newJSON == "" {
		return newJSON
	}
	// 用 map 解析以保留 newJSON 里的所有字段（含 template）
	var oldM, newM map[string]interface{}
	if err := json.Unmarshal([]byte(oldJSON), &oldM); err != nil {
		return newJSON
	}
	if err := json.Unmarshal([]byte(newJSON), &newM); err != nil {
		return newJSON
	}
	restore := func(field string) {
		if v, ok := newM[field].(string); ok && v == "********" {
			if oldV, ok := oldM[field]; ok {
				newM[field] = oldV
			}
		}
	}
	switch channelType {
	case "email":
		restore("password")
	case "dingtalk", "wechat_app", "feishu":
		restore("secret")
	}
	if b, err := json.Marshal(newM); err == nil {
		return string(b)
	}
	return newJSON
}

func (a *AdminAPI) skillDir() string {
	return piagent.SkillsDir()
}

func (a *AdminAPI) handleAISkills(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		skills, err := piagent.LoadSkillsFromDir(a.skillDir())
		if err != nil {
			log.Printf("[AdminAPI] 加载 Skills 失败: %v", err)
			writeError(w, 500, "加载 Skills 失败")
			return
		}
		writeJSON(w, map[string]any{"items": skills, "total": len(skills)})

	case "POST":
		var skill piagent.Skill
		if err := json.NewDecoder(r.Body).Decode(&skill); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		if skill.Name == "" {
			writeError(w, 400, "名称不能为空")
			return
		}
		if skill.Instruction == "" {
			writeError(w, 400, "指令内容不能为空")
			return
		}
		if _, err := piagent.ReadSkillFromDir(a.skillDir() + "/" + skill.Name); err == nil {
			writeError(w, 409, "同名 Skill 已存在")
			return
		}
		if err := piagent.WriteSkillToDir(a.skillDir(), skill); err != nil {
			log.Printf("[AdminAPI] 创建 Skill 失败: %v", err)
			writeError(w, 500, "创建 Skill 失败: "+err.Error())
			return
		}
		a.reloadAgentSkills()
		log.Printf("[AdminAPI] 创建 Skill: %s", skill.Name)
		writeJSON(w, skill)

	default:
		writeError(w, 405, "仅支持 GET/POST 方法")
	}
}

func (a *AdminAPI) handleAISkillByName(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/promai/ai/skills/"), "/")
	if name == "" {
		writeError(w, 400, "缺少技能名称")
		return
	}

	switch r.Method {
	case "GET":
		skillDir := a.skillDir() + "/" + name
		skill, err := piagent.ReadSkillFromDir(skillDir)
		if err != nil {
			writeError(w, 404, "Skill 不存在")
			return
		}
		writeJSON(w, skill)

	case "POST":
		var skill piagent.Skill
		if err := json.NewDecoder(r.Body).Decode(&skill); err != nil {
			writeError(w, 400, "请求体格式错误")
			return
		}
		skill.Name = name // 确保 name 和路径一致
		if err := piagent.WriteSkillToDir(a.skillDir(), skill); err != nil {
			log.Printf("[AdminAPI] 更新 Skill 失败: %v", err)
			writeError(w, 500, "更新 Skill 失败: "+err.Error())
			return
		}
		a.reloadAgentSkills()
		log.Printf("[AdminAPI] 更新 Skill: %s", name)
		writeJSON(w, skill)

	case "DELETE":
		if err := piagent.DeleteSkillFromDir(a.skillDir(), name); err != nil {
			writeError(w, 404, "Skill 不存在")
			return
		}
		a.reloadAgentSkills()
		log.Printf("[AdminAPI] 删除 Skill: %s", name)
		writeJSON(w, map[string]bool{"success": true})

	default:
		writeError(w, 405, "仅支持 GET/POST/DELETE 方法")
	}
}

func (a *AdminAPI) handleAISkillManifest(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeError(w, 405, "仅支持 GET 方法")
		return
	}
	skills, err := piagent.LoadSkillsFromDir(a.skillDir())
	if err != nil {
		writeError(w, 500, "加载 Skills 失败")
		return
	}
	type manifestEntry struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Enabled     bool   `json:"enabled"`
		Invocable   bool   `json:"user_invocable"`
	}
	entries := make([]manifestEntry, 0, len(skills))
	for _, s := range skills {
		entries = append(entries, manifestEntry{
			Name:        s.Name,
			Description: s.Description,
			Enabled:     s.Enabled,
			Invocable:   s.UserInvocable,
		})
	}
	writeJSON(w, map[string]any{
		"source": "workspace",
		"count":  len(entries),
		"skills": entries,
	})
}

type skillStat struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

func (a *AdminAPI) handleAISkillStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeError(w, 405, "仅支持 GET 方法")
		return
	}
	type result struct {
		SkillName string `json:"skill_name"`
		Count     int64  `json:"count"`
	}
	var rows []result
	a.db.Model(&database.SkillUsage{}).
		Select("skill_name, count(*) as count").
		Group("skill_name").
		Order("count desc").
		Scan(&rows)
	if rows == nil {
		rows = []result{}
	}
	writeJSON(w, rows)
}

func (a *AdminAPI) handleAISkillTrend(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeError(w, 405, "仅支持 GET 方法")
		return
	}
	name := r.URL.Query().Get("name")
	days := r.URL.Query().Get("days")
	if days == "" {
		days = "14"
	}

	type result struct {
		Day   string `json:"day"`
		Count int64  `json:"count"`
	}
	var rows []result
	n, _ := strconv.Atoi(days)
	if n <= 0 || n > 365 {
		n = 14
	}
	since := time.Now().AddDate(0, 0, -n)
	tx := a.db.Model(&database.SkillUsage{}).
		Select("day, count(*) as count").
		Where("day >= ?", since.Format("2006-01-02"))
	if name != "" {
		tx = tx.Where("skill_name = ?", name)
	}
	tx.Group("day").Order("day asc").Scan(&rows)
	if rows == nil {
		rows = []result{}
	}
	writeJSON(w, rows)
}

func (a *AdminAPI) reloadAgentSkills() {
	if piagent.ReloadSkillsFunc != nil {
		piagent.ReloadSkillsFunc()
	}
}
