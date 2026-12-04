package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

type CheckJob struct {
	ID         string    `json:"id"`
	SubID      int64     `json:"subscriptionId"`
	Total      int       `json:"total"`
	Done       int       `json:"done"`
	Running    bool      `json:"running"`
	Error      string    `json:"error,omitempty"`
	Level      string    `json:"level"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt,omitempty"`

	mu      sync.Mutex
	cancel  context.CancelFunc
	results map[int64]CheckResult
}

func (j *CheckJob) snapshot() map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	value := map[string]any{
		"id":             j.ID,
		"subscriptionId": j.SubID,
		"total":          j.Total,
		"done":           j.Done,
		"running":        j.Running,
		"level":          j.Level,
		"startedAt":      j.StartedAt,
	}
	if j.Error != "" {
		value["error"] = j.Error
	}
	if !j.FinishedAt.IsZero() {
		value["finishedAt"] = j.FinishedAt
	}
	return value
}

type checkManager struct {
	app  *application
	mu   sync.Mutex
	jobs map[string]*CheckJob
}

func newCheckManager(app *application) *checkManager {
	return &checkManager{app: app, jobs: map[string]*CheckJob{}}
}

func (m *checkManager) mihomoBinary() string {
	if m := strings.TrimSpace(m.app.mihomoPath); m != "" {
		if _, err := os.Stat(m); err == nil {
			return m
		}
	}
	if m := strings.TrimSpace(os.Getenv("MIHOMO_PATH")); m != "" {
		if _, err := os.Stat(m); err == nil {
			return m
		}
	}
	for _, name := range []string{"mihomo", "clash-meta", "clash"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}

func (m *checkManager) mihomoAvailable() bool { return m.mihomoBinary() != "" }

func (m *checkManager) activeForSubscription(subID int64) *CheckJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, job := range m.jobs {
		job.mu.Lock()
		running := job.Running
		job.mu.Unlock()
		if running && job.SubID == subID {
			return job
		}
	}
	return nil
}

func (m *checkManager) addJob(subID int64, total int, level string) (*CheckJob, context.Context, error) {
	id, err := newSecret(12)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &CheckJob{ID: id, SubID: subID, Total: total, Running: true, Level: level, StartedAt: time.Now(), cancel: cancel, results: map[int64]CheckResult{}}
	m.mu.Lock()
	// Garbage collect jobs finished more than ten minutes ago.
	for key, old := range m.jobs {
		old.mu.Lock()
		finished := !old.Running && !old.FinishedAt.IsZero() && time.Since(old.FinishedAt) > 10*time.Minute
		old.mu.Unlock()
		if finished {
			delete(m.jobs, key)
		}
	}
	m.jobs[id] = job
	m.mu.Unlock()
	return job, ctx, nil
}

func (m *checkManager) Get(id string) *CheckJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.jobs[id]
}

func (a *application) registerCheckRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/subscriptions/{id}/check", func(w http.ResponseWriter, r *http.Request) {
		user := userFrom(r)
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "订阅 ID 无效"})
			return
		}
		sub := a.store.GetSubscription(id)
		if sub == nil || !a.canAccessSubscription(user, sub) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "订阅不存在"})
			return
		}
		if len(sub.Nodes) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "订阅还没有节点"})
			return
		}
		if active := a.checker.activeForSubscription(id); active != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "该订阅已有检测任务正在运行", "job": active.snapshot()})
			return
		}
		level := "tcp"
		if a.checker.mihomoAvailable() {
			level = "proxy"
		}
		job, ctx, err := a.checker.addJob(id, len(sub.Nodes), level)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法创建检测任务"})
			return
		}
		a.store.Audit(user.ID, user.Username, "check_started", sub.Name, requestIP(r))
		go a.runCheckJob(ctx, job, sub)
		writeJSON(w, http.StatusAccepted, map[string]any{"job": job.snapshot()})
	})

	mux.HandleFunc("POST /api/subscriptions/{id}/nodes/{nodeId}/check", func(w http.ResponseWriter, r *http.Request) {
		user := userFrom(r)
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "订阅 ID 无效"})
			return
		}
		nodeID, err := strconv.ParseInt(r.PathValue("nodeId"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "节点 ID 无效"})
			return
		}
		sub := a.store.GetSubscription(id)
		if sub == nil || !a.canAccessSubscription(user, sub) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "订阅不存在"})
			return
		}
		var node *Node
		for _, candidate := range sub.Nodes {
			if candidate.ID == nodeID {
				node = candidate
				break
			}
		}
		if node == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "节点不存在"})
			return
		}
		level := "tcp"
		if a.checker.mihomoAvailable() {
			level = "proxy"
		}
		job, ctx, err := a.checker.addJob(id, 1, level)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法创建检测任务"})
			return
		}
		go a.runCheckJob(ctx, job, &Subscription{ID: sub.ID, Nodes: []*Node{node}})
		writeJSON(w, http.StatusAccepted, map[string]any{"job": job.snapshot()})
	})

	mux.HandleFunc("GET /api/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		job := a.checker.Get(r.PathValue("id"))
		if job == nil || !a.canAccessSubscription(userFrom(r), a.store.GetSubscription(job.SubID)) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "任务不存在"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"job": job.snapshot()})
	})

	mux.HandleFunc("POST /api/jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		job := a.checker.Get(r.PathValue("id"))
		if job == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "任务不存在"})
			return
		}
		if !a.canAccessSubscription(userFrom(r), a.store.GetSubscription(job.SubID)) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "任务不存在"})
			return
		}
		job.mu.Lock()
		cancel := job.cancel
		job.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /api/check-settings", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"settings": a.store.Settings(), "mihomoReady": a.checker.mihomoAvailable()})
	})

	mux.HandleFunc("PUT /api/check-settings", func(w http.ResponseWriter, r *http.Request) {
		admin := a.requireAdmin(w, r)
		if admin == nil {
			return
		}
		var request CheckSettings
		if !decodeJSON(w, r, &request) {
			return
		}
		settings, err := a.store.UpdateSettings(func(next *CheckSettings) error {
			if request.IntervalMin < 1 || request.IntervalMin > 1440 {
				return errors.New("检测间隔需为 1–1440 分钟")
			}
			if request.TimeoutSeconds < 1 || request.TimeoutSeconds > 60 {
				return errors.New("超时时间需为 1–60 秒")
			}
			if request.Concurrency < 1 || request.Concurrency > 32 {
				return errors.New("并发数需为 1–32")
			}
			if request.SpeedBytes < 0 || request.SpeedBytes > 100<<20 {
				return errors.New("测速大小需在 0–100 MB 之间")
			}
			for _, raw := range []string{request.TestURL, request.SpeedURL} {
				parsed, err := url.Parse(raw)
				if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
					return errors.New("检测地址必须是有效的 http/https URL")
				}
			}
			next.AutoCheck = request.AutoCheck
			next.IntervalMin = request.IntervalMin
			next.TimeoutSeconds = request.TimeoutSeconds
			next.Concurrency = request.Concurrency
			next.SpeedTest = request.SpeedTest
			next.SpeedBytes = request.SpeedBytes
			next.TestURL = request.TestURL
			next.SpeedURL = request.SpeedURL
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		a.store.Audit(admin.ID, admin.Username, "check_settings_updated", fmt.Sprintf("auto=%v interval=%dm", settings.AutoCheck, settings.IntervalMin), requestIP(r))
		writeJSON(w, http.StatusOK, map[string]any{"settings": settings})
	})
}

// ---- job execution ----

func (a *application) runCheckJob(ctx context.Context, job *CheckJob, sub *Subscription) {
	settings := a.store.Settings()
	timeout := time.Duration(settings.TimeoutSeconds) * time.Second
	concurrency := settings.Concurrency
	if concurrency < 1 || concurrency > 32 {
		concurrency = 4
	}
	nodes := append([]*Node(nil), sub.Nodes...)
	if len(nodes) == 0 {
		job.mu.Lock()
		job.Running = false
		job.FinishedAt = time.Now()
		job.mu.Unlock()
		return
	}
	var engine *mihomoEngine
	var engineErr error
	if a.checker.mihomoAvailable() {
		engine, engineErr = startMihomo(a.checker.mihomoBinary(), nodes, filepath.Dir(a.store.Path()))
		if engine != nil {
			defer engine.Stop()
		}
	}
	if engineErr != nil {
		job.mu.Lock()
		job.Error = "代理级检测不可用，仅完成 TCP 探测：" + engineErr.Error()
		job.Level = "tcp"
		job.mu.Unlock()
	}

	workers := concurrency
	if len(nodes) < workers {
		workers = len(nodes)
	}
	type work struct{ node *Node }
	queue := make(chan *Node)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for node := range queue {
				if ctx.Err() != nil {
					return
				}
				result := checkOne(ctx, node, engine, settings, timeout)
				job.mu.Lock()
				job.results[node.ID] = result
				job.Done++
				job.mu.Unlock()
			}
		}()
	}
loop:
	for _, node := range nodes {
		select {
		case queue <- node:
		case <-ctx.Done():
			break loop
		}
	}
	close(queue)
	wg.Wait()
	job.mu.Lock()
	results := make(map[int64]CheckResult, len(job.results))
	for id, result := range job.results {
		results[id] = result
	}
	job.mu.Unlock()
	a.store.ApplyChecks(job.SubID, results)
	job.mu.Lock()
	job.Running = false
	job.FinishedAt = time.Now()
	if ctx.Err() != nil {
		job.Error = "检测任务已取消"
	}
	job.mu.Unlock()
}

func isUDPProtocol(protocol string) bool {
	return protocol == "hysteria2" || protocol == "tuic"
}

func checkOne(ctx context.Context, node *Node, engine *mihomoEngine, settings CheckSettings, timeout time.Duration) CheckResult {
	if engine != nil {
		proxyResult := engine.check(ctx, node, settings, timeout)
		if isUDPProtocol(node.Protocol) {
			return proxyResult
		}
		tcpResult := tcpCheck(ctx, node, timeout)
		if tcpResult.Status == "ok" && tcpResult.TCPMs > 0 {
			proxyResult.TCPMs = tcpResult.TCPMs
		}
		return proxyResult
	}
	if isUDPProtocol(node.Protocol) {
		return CheckResult{Status: "udp_untested", Level: "tcp", CheckedAt: time.Now(), Error: "UDP / QUIC 节点需要代理级检测（配置 mihomo 内核）"}
	}
	return tcpCheck(ctx, node, timeout)
}

func tcpCheck(ctx context.Context, node *Node, timeout time.Duration) CheckResult {
	result := CheckResult{Status: "unchecked", Level: "tcp", CheckedAt: time.Now()}
	address := net.JoinHostPort(node.Server, strconv.Itoa(node.Port))
	start := time.Now()
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		result.Status = "timeout"
		if !isTimeout(err) {
			result.Status = "error"
		}
		result.Error = "TCP 连接失败：" + trimError(err)
		result.TCPMs = time.Since(start).Milliseconds()
		return result
	}
	result.TCPMs = time.Since(start).Milliseconds()
	result.Status = "ok"
	if needsTLSHandshake(node.Proxy) {
		serverName := first(text(node.Proxy["servername"]), text(node.Proxy["sni"]), node.Server)
		tlsConn := tls.Client(conn, &tls.Config{InsecureSkipVerify: true, ServerName: serverName})
		_ = tlsConn.SetDeadline(time.Now().Add(timeout))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			result.Status = "tls_error"
			result.Error = "TLS 握手失败：" + trimError(err)
			_ = tlsConn.Close()
			return result
		}
		_ = tlsConn.Close()
	} else {
		_ = conn.Close()
	}
	return result
}

func needsTLSHandshake(p Proxy) bool {
	if object(p["reality-opts"]) != nil {
		return false
	}
	if boolean(p["tls"]) {
		return true
	}
	kind := text(p["type"])
	return kind == "trojan" || kind == "anytls"
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func trimError(err error) string {
	message := err.Error()
	if len(message) > 200 {
		message = message[:200] + "…"
	}
	return message
}

// ---- optional mihomo engine ----

type mihomoEngine struct {
	cmd        *exec.Cmd
	dir        string
	ports      map[int64]int
	controller string
	secret     string
}

type engineListener struct {
	Name   string `yaml:"name"`
	Type   string `yaml:"type"`
	Port   int    `yaml:"port"`
	Listen string `yaml:"listen"`
	Proxy  string `yaml:"proxy"`
}

func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func startMihomo(binary string, nodes []*Node, tempBase string) (*mihomoEngine, error) {
	dir, err := os.MkdirTemp(tempBase, ".mihomo-check-*")
	if err != nil {
		return nil, err
	}
	engine := &mihomoEngine{dir: dir, ports: map[int64]int{}}
	controllerPort, err := freePort()
	if err != nil {
		engine.Stop()
		return nil, err
	}
	engine.secret, err = newSecret(24)
	if err != nil {
		engine.Stop()
		return nil, err
	}
	engine.controller = "127.0.0.1:" + strconv.Itoa(controllerPort)
	proxies := make([]Proxy, 0, len(nodes))
	listeners := make([]engineListener, 0, len(nodes))
	names := map[string]bool{}
	for _, node := range nodes {
		name := text(node.Proxy["name"])
		if name == "" || names[name] {
			continue
		}
		port, err := freePort()
		if err != nil {
			continue
		}
		names[name] = true
		engine.ports[node.ID] = port
		proxies = append(proxies, node.Proxy)
		listeners = append(listeners, engineListener{Name: "check-" + strconv.FormatInt(node.ID, 10), Type: "mixed", Port: port, Listen: "127.0.0.1", Proxy: name})
	}
	if len(proxies) == 0 {
		engine.Stop()
		return nil, errors.New("没有可用于代理级检测的节点")
	}
	config := map[string]any{
		"log-level":           "silent",
		"mode":                "rule",
		"allow-lan":           false,
		"bind-address":        "127.0.0.1",
		"external-controller": engine.controller,
		"secret":              engine.secret,
		"proxies":             proxies,
		"listeners":           listeners,
		"rules":               []string{"MATCH,DIRECT"},
	}
	raw, err := yaml.Marshal(config)
	if err != nil {
		engine.Stop()
		return nil, err
	}
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		engine.Stop()
		return nil, err
	}
	engine.cmd = exec.Command(binary, "-d", dir, "-f", configPath)
	engine.cmd.Dir = dir
	var stderr strings.Builder
	engine.cmd.Stderr = &stderr
	if err := engine.cmd.Start(); err != nil {
		engine.Stop()
		return nil, err
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if engine.cmd.ProcessState != nil && engine.cmd.ProcessState.Exited() {
			break
		}
		request, _ := http.NewRequest(http.MethodGet, "http://"+engine.controller+"/version", nil)
		request.Header.Set("Authorization", "Bearer "+engine.secret)
		client := http.Client{Timeout: 500 * time.Millisecond}
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return engine, nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	message := strings.TrimSpace(stderr.String())
	if len(message) > 300 {
		message = message[len(message)-300:]
	}
	engine.Stop()
	if message == "" {
		message = "mihomo 启动超时"
	}
	return nil, errors.New(message)
}

func (e *mihomoEngine) Stop() {
	if e.cmd != nil && e.cmd.Process != nil {
		_ = e.cmd.Process.Kill()
		_, _ = e.cmd.Process.Wait()
	}
	if e.dir != "" {
		_ = os.RemoveAll(e.dir)
	}
}

func (e *mihomoEngine) proxyClient(port int, timeout time.Duration) *http.Client {
	proxyURL := &url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(port)}
	transport := &http.Transport{
		Proxy:                 http.ProxyURL(proxyURL),
		DisableKeepAlives:     true,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true},
		ResponseHeaderTimeout: timeout,
	}
	return &http.Client{Transport: transport, Timeout: timeout}
}

func (e *mihomoEngine) check(ctx context.Context, node *Node, settings CheckSettings, timeout time.Duration) CheckResult {
	port, ok := e.ports[node.ID]
	if !ok {
		return CheckResult{Status: "proxy_error", Level: "proxy", CheckedAt: time.Now(), Error: "节点未加入检测内核"}
	}
	result := CheckResult{Status: "proxy_error", Level: "proxy", CheckedAt: time.Now()}
	client := e.proxyClient(port, timeout)
	start := time.Now()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, settings.TestURL, nil)
	if err != nil {
		result.Error = "检测地址无效"
		return result
	}
	request.Header.Set("User-Agent", "proxy-yaml-tool-check/1.0")
	response, err := client.Do(request)
	if err != nil {
		result.Error = "代理请求失败：" + trimError(err)
		return result
	}
	_, _ = io.CopyN(io.Discard, response.Body, 4096)
	_ = response.Body.Close()
	result.ProxyMs = time.Since(start).Milliseconds()
	if response.StatusCode >= 400 {
		result.Error = fmt.Sprintf("测试地址返回 HTTP %d", response.StatusCode)
		return result
	}
	result.Status = "proxy_ok"
	if settings.SpeedTest && settings.SpeedBytes > 0 {
		speed, err := e.speedTest(ctx, port, settings)
		if err != nil {
			result.Error = "测速失败：" + trimError(err)
		} else {
			result.SpeedMbps = speed
		}
	}
	return result
}

func (e *mihomoEngine) speedTest(ctx context.Context, port int, settings CheckSettings) (float64, error) {
	client := e.proxyClient(port, 60*time.Second)
	speedURL := settings.SpeedURL
	if strings.Contains(speedURL, "%d") {
		speedURL = fmt.Sprintf(speedURL, settings.SpeedBytes)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, speedURL, nil)
	if err != nil {
		return 0, err
	}
	request.Header.Set("User-Agent", "proxy-yaml-tool-check/1.0")
	start := time.Now()
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return 0, fmt.Errorf("测速地址返回 HTTP %d", response.StatusCode)
	}
	written, err := io.CopyN(io.Discard, response.Body, settings.SpeedBytes)
	elapsed := time.Since(start).Seconds()
	if elapsed <= 0 {
		return 0, nil
	}
	if err != nil && !errors.Is(err, io.EOF) && written == 0 {
		return 0, err
	}
	if written == 0 {
		return 0, nil
	}
	return float64(written) * 8 / elapsed / 1e6, nil
}

// ---- scheduler ----

func (a *application) startCheckScheduler(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.runScheduledChecks()
			}
		}
	}()
}

func (a *application) runScheduledChecks() {
	settings := a.store.Settings()
	if !settings.AutoCheck {
		return
	}
	interval := time.Duration(settings.IntervalMin) * time.Minute
	if interval < time.Minute {
		interval = time.Minute
	}
	if !settings.LastAutoCheck.IsZero() && time.Since(settings.LastAutoCheck) < interval {
		return
	}
	subs := a.store.ListSubscriptions(0, true)
	if len(subs) == 0 {
		return
	}
	// Reserve the slot before starting, even if individual jobs fail.
	_, _ = a.store.UpdateSettings(func(next *CheckSettings) error {
		next.LastAutoCheck = time.Now()
		return nil
	})
	for _, sub := range subs {
		if !sub.Enabled || len(sub.Nodes) == 0 || a.checker.activeForSubscription(sub.ID) != nil {
			continue
		}
		level := "tcp"
		if a.checker.mihomoAvailable() {
			level = "proxy"
		}
		job, jobCtx, err := a.checker.addJob(sub.ID, len(sub.Nodes), level)
		if err != nil {
			continue
		}
		go a.runCheckJob(jobCtx, job, sub)
	}
}
