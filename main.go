package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed static/*
var assets embed.FS

type application struct {
	templatePath, token string
	allowRemote         bool
	subscriptionMu      sync.RWMutex
	subscriptionYAML    string
	v2raySubscription   string
	v2rayReady          bool

	store      *Store
	limiter    *loginLimiter
	checker    *checkManager
	mihomoPath string
}

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeJSON(w, 415, map[string]any{"error": "请使用 JSON 请求"})
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(target); err != nil {
		writeJSON(w, 400, map[string]any{"error": "请求格式错误或超过 4 MB"})
		return false
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		writeJSON(w, 400, map[string]any{"error": "请求只能包含一个 JSON 对象"})
		return false
	}
	return true
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
}

// handler wires the production application, or the legacy single-subscription
// tool used by the original test suite when no store is configured.
func (a *application) handler() http.Handler {
	mux := http.NewServeMux()
	if a.store == nil {
		a.registerLegacy(mux)
		static, _ := fs.Sub(assets, "static")
		mux.Handle("GET /", http.FileServer(http.FS(static)))
		return a.wrapLegacy(mux)
	}
	a.registerAuth(mux)
	a.registerSubscriptionRoutes(mux)
	a.registerCheckRoutes(mux)
	mux.HandleFunc("GET /sub/{id}/{file}", a.publicSubscription)
	mux.HandleFunc("GET /sub/", http.NotFound)
	mux.HandleFunc("GET /api/system", func(w http.ResponseWriter, r *http.Request) {
		value := map[string]any{
			"mihomoReady": a.checker.mihomoAvailable(),
			"goVersion":   runtime.Version(),
		}
		if user := userFrom(r); user != nil && user.Role == "admin" {
			value["dataFile"] = a.store.Path()
		}
		writeJSON(w, http.StatusOK, value)
	})
	mux.HandleFunc("GET /login.html", a.serveLogin)
	mux.HandleFunc("GET /console.html", a.serveConsole)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		a.serveConsole(w, r)
	})
	for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		mux.HandleFunc(method+" /api/", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "接口不存在"})
		})
	}
	static, _ := fs.Sub(assets, "static")
	for _, name := range []string{"console.js", "console.css", "login.js", "style.css"} {
		mux.Handle("GET /"+name, http.FileServer(http.FS(static)))
	}
	return a.wrapProduction(mux)
}

func (a *application) serveConsole(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(assets, "static/console.html")
	if err != nil {
		http.Error(w, "页面未找到", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func (a *application) serveLogin(w http.ResponseWriter, r *http.Request) {
	if userFrom(r) != nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	data, err := fs.ReadFile(assets, "static/login.html")
	if err != nil {
		http.Error(w, "页面未找到", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func (a *application) hostAllowed(r *http.Request) bool {
	if a.allowRemote {
		return true
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

func (a *application) sameOrigin(r *http.Request) bool {
	if origin := r.Header.Get("Origin"); origin != "" {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host != r.Host {
			return false
		}
	}
	return r.Header.Get("Sec-Fetch-Site") != "cross-site"
}

func (a *application) productionPublic(path string) bool {
	switch path {
	case "/login.html", "/login.js", "/console.css", "/console.js", "/style.css", "/api/auth/login":
		return true
	}
	return strings.HasPrefix(path, "/sub/")
}

func (a *application) wrapProduction(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		if !a.hostAllowed(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "仅允许本机访问"})
			return
		}
		if unsafeMethod(r.Method) && !a.sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "跨站请求已拒绝"})
			return
		}
		now := time.Now()
		session, user := a.sessionFromRequest(r, now)
		if session != nil && user != nil {
			ctx := context.WithValue(r.Context(), userContextKey, user)
			ctx = context.WithValue(ctx, sessionContextKey, session)
			r = r.WithContext(ctx)
		}
		public := a.productionPublic(r.URL.Path)
		if !public {
			if user == nil {
				if strings.HasPrefix(r.URL.Path, "/api/") {
					writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "请先登录"})
					return
				}
				http.Redirect(w, r, "/login.html", http.StatusFound)
				return
			}
			if user.MustChangePassword && strings.HasPrefix(r.URL.Path, "/api/") {
				switch r.URL.Path {
				case "/api/auth/password", "/api/auth/logout", "/api/session":
				default:
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "请先修改初始密码", "code": "password_change_required"})
					return
				}
			}
			if unsafeMethod(r.Method) && strings.HasPrefix(r.URL.Path, "/api/") {
				token := r.Header.Get("X-CSRF-Token")
				if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(session.CSRF)) != 1 {
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "请求校验失败，请刷新页面后重试"})
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *application) wrapLegacy(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		if !a.hostAllowed(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "仅允许本机访问"})
			return
		}
		if !a.sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "跨站请求已拒绝"})
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("X-App-Token") != a.token {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "会话已变化，请刷新页面"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// registerLegacy keeps the original single-subscription tool available to the
// existing HTTP tests. It is never used once a store has been configured.
func (a *application) registerLegacy(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]any{"token": a.token}) })
	mux.HandleFunc("GET /api/template", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-App-Token") != a.token {
			writeJSON(w, 403, map[string]any{"error": "请刷新页面后重试"})
			return
		}
		if r.URL.Query().Get("blank") == "1" {
			writeJSON(w, 200, map[string]any{"yaml": blankTemplate, "name": "空白模板"})
			return
		}
		content, err := os.ReadFile(a.templatePath)
		if err != nil {
			writeJSON(w, 200, map[string]any{"yaml": blankTemplate, "name": "空白模板", "warning": "未找到本机 template.yaml，已加载空白模板；也可以上传配置文件"})
			return
		}
		if len(content) > 4<<20 {
			writeJSON(w, 400, map[string]any{"error": "模板超过 4 MB"})
			return
		}
		writeJSON(w, 200, map[string]any{"yaml": string(content), "name": filepath.Base(a.templatePath)})
	})
	mux.HandleFunc("GET /subscription.yaml", func(w http.ResponseWriter, r *http.Request) {
		a.subscriptionMu.RLock()
		content := a.subscriptionYAML
		a.subscriptionMu.RUnlock()
		if content == "" {
			http.Error(w, "尚未生成订阅，请先在网页中转换节点。", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
		w.Header().Set("Content-Disposition", "inline; filename=proxy-yaml-subscription.yaml")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, content)
	})
	mux.HandleFunc("POST /api/convert", func(w http.ResponseWriter, r *http.Request) {
		var request ConvertRequest
		if !decodeJSON(w, r, &request) {
			return
		}
		result, err := Convert(r.Context(), request)
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		a.subscriptionMu.Lock()
		a.subscriptionYAML = result.YAML
		a.subscriptionMu.Unlock()
		result.SubscriptionURL = "http://" + r.Host + "/subscription.yaml"
		writeJSON(w, 200, result)
	})
	mux.HandleFunc("POST /api/rename", func(w http.ResponseWriter, r *http.Request) {
		var request RenameRequest
		if !decodeJSON(w, r, &request) {
			return
		}
		content, err := renameYAML(request.YAML, request.Names)
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		a.subscriptionMu.Lock()
		a.subscriptionYAML = content
		a.subscriptionMu.Unlock()
		writeJSON(w, 200, map[string]any{"yaml": content, "subscriptionURL": "http://" + r.Host + "/subscription.yaml"})
	})
	mux.HandleFunc("POST /api/delete", func(w http.ResponseWriter, r *http.Request) {
		var request DeleteRequest
		if !decodeJSON(w, r, &request) {
			return
		}
		result, err := deleteYAML(request.YAML, request.Index)
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		a.subscriptionMu.Lock()
		a.subscriptionYAML = result.YAML
		a.subscriptionMu.Unlock()
		result.SubscriptionURL = "http://" + r.Host + "/subscription.yaml"
		writeJSON(w, 200, result)
	})
	a.registerV2Ray(mux)
}

func ensureInitialAdmin(store *Store) error {
	if store.UserCount() > 0 {
		return nil
	}
	username := strings.TrimSpace(os.Getenv("ADMIN_USERNAME"))
	if username == "" {
		username = "admin"
	}
	if err := validateUsername(username); err != nil {
		return fmt.Errorf("ADMIN_USERNAME 无效：%w", err)
	}
	password := os.Getenv("ADMIN_INITIAL_PASSWORD")
	if password == "" {
		password = os.Getenv("PROXY_ADMIN_PASSWORD")
	}
	generated := false
	if password == "" {
		var err error
		password, err = generatePassword()
		if err != nil {
			return err
		}
		generated = true
	}
	if err := validatePassword(password, username); err != nil {
		return fmt.Errorf("初始管理员密码不符合要求：%w", err)
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	if _, err := store.CreateUser(username, hash, "admin", true); err != nil {
		return err
	}
	fmt.Printf("已创建初始管理员账号：%s\n", username)
	if generated {
		fmt.Printf("初始密码（仅显示这一次，请立即登录并修改）：%s\n", password)
	} else {
		fmt.Println("初始密码来自环境变量 ADMIN_INITIAL_PASSWORD；首次登录后必须修改。")
	}
	return nil
}

func run() error {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "convert" {
		return convertCLI(args[1:])
	}
	if len(args) > 0 && args[0] == "bbr" {
		return bbrCLI(args[1:])
	}
	if len(args) > 0 && args[0] == "reset-password" {
		return resetPasswordCLI(args[1:])
	}
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	flags := flag.NewFlagSet("proxy-yaml-web", flag.ContinueOnError)
	addr := flags.String("listen", "127.0.0.1:8732", "网页监听地址；0.0.0.0:8732 允许远程访问")
	templatePath := flags.String("template", "./template.yaml", "默认 YAML 模板路径")
	dataDir := flags.String("data", "./data", "数据目录；保存账号、订阅、节点与检测记录")
	mihomoPath := flags.String("mihomo", "", "可选的 mihomo / clash-meta 可执行文件路径，用于代理级检测与测速")
	if err := flags.Parse(args); err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(*addr)
	if err != nil {
		return fmt.Errorf("监听地址格式错误，请使用 IP:端口，例如 0.0.0.0:8732：%w", err)
	}
	ip := net.ParseIP(host)
	allowRemote := host != "localhost" && (ip == nil || !ip.IsLoopback())
	var random [24]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	store, err := OpenStore(*dataDir)
	if err != nil {
		return err
	}
	if err := ensureInitialAdmin(store); err != nil {
		return err
	}
	a := &application{
		templatePath: *templatePath,
		token:        hex.EncodeToString(random[:]),
		allowRemote:  allowRemote,
		store:        store,
		limiter:      newLoginLimiter(),
		mihomoPath:   *mihomoPath,
	}
	a.checker = newCheckManager(a)
	a.startCheckScheduler(context.Background())
	server := &http.Server{Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 60 * time.Second}
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	fmt.Printf("节点订阅管理工具：http://%s\n", listener.Addr())
	fmt.Printf("数据文件：%s（权限 0600，请定期备份）\n", store.Path())
	if allowRemote {
		fmt.Println("已启用远程访问。登录密码与订阅令牌会经过网络传输，生产环境请务必使用 HTTPS 反向代理。")
	}
	if a.checker.mihomoAvailable() {
		fmt.Println("已发现 mihomo 内核：将执行代理级有效性、延迟与测速检测。")
	} else {
		fmt.Println("未发现 mihomo 内核：仅执行 TCP / TLS 探测；安装 mihomo 后可用 -mihomo 指定路径以启用代理级检测与测速。")
	}
	return server.Serve(listener)
}

func resetPasswordCLI(args []string) error {
	flags := flag.NewFlagSet("reset-password", flag.ContinueOnError)
	dataDir := flags.String("data", "./data", "数据目录")
	username := flags.String("username", "admin", "要重置密码的用户名")
	password := flags.String("password", "", "新密码；省略则随机生成")
	if err := flags.Parse(args); err != nil {
		return err
	}
	store, err := OpenStore(*dataDir)
	if err != nil {
		return err
	}
	user := store.FindUser(*username)
	if user == nil {
		return fmt.Errorf("用户不存在：%s", *username)
	}
	next := *password
	generated := false
	if next == "" {
		next, err = generatePassword()
		if err != nil {
			return err
		}
		generated = true
	}
	if err := validatePassword(next, user.Username); err != nil {
		return err
	}
	hash, err := hashPassword(next)
	if err != nil {
		return err
	}
	if _, err := store.UpdateUser(user.ID, func(updated *User) error {
		updated.PasswordHash = hash
		updated.MustChangePassword = true
		updated.Disabled = false
		return nil
	}); err != nil {
		return err
	}
	store.DeleteUserSessions(user.ID, "")
	store.Audit(0, "cli", "password_reset", user.Username, "local")
	if generated {
		fmt.Printf("已重置用户 %s 的密码（仅显示一次）：%s\n", user.Username, next)
	} else {
		fmt.Printf("已重置用户 %s 的密码。\n", user.Username)
	}
	fmt.Println("该用户下次登录后必须修改密码。")
	return nil
}

func convertCLI(args []string) error {
	flags := flag.NewFlagSet("convert", flag.ContinueOnError)
	template := flags.String("template", "./template.yaml", "模板路径")
	links := flags.String("links", "", "分享链接文件，每行一个")
	output := flags.String("output", "", "输出文件（省略则写到 stdout）")
	country := flags.Bool("country", false, "通过 ipwho.is 查询 IP 国家")
	clean := flags.Bool("dedup", true, "清理模板内重复配置")
	if err := flags.Parse(args); err != nil {
		return err
	}
	content, err := os.ReadFile(*template)
	if err != nil {
		return err
	}
	request := ConvertRequest{Template: string(content), Options: ConvertOptions{CleanExisting: *clean, SyncGroups: true, Country: *country, MarkExisting: *country}}
	if *links != "" {
		raw, err := os.ReadFile(*links)
		if err != nil {
			return err
		}
		request.Links = string(raw)
	}
	result, err := Convert(context.Background(), request)
	if err != nil {
		return err
	}
	for _, warning := range result.Warnings {
		fmt.Fprintln(os.Stderr, warning)
	}
	if *output == "" {
		fmt.Print(result.YAML)
		return nil
	}
	if _, err := os.Stat(*output); err == nil {
		backup := *output + ".bak"
		for i := 2; ; i++ {
			if _, err := os.Stat(backup); errors.Is(err, os.ErrNotExist) {
				break
			}
			backup = fmt.Sprintf("%s.bak.%d", *output, i)
		}
		original, err := os.ReadFile(*output)
		if err != nil {
			return err
		}
		if err := os.WriteFile(backup, original, 0600); err != nil {
			return err
		}
	}
	return os.WriteFile(*output, []byte(result.YAML), 0600)
}

func bbrCLI(args []string) error {
	flags := flag.NewFlagSet("bbr", flag.ContinueOnError)
	dryRun := flags.Bool("dry-run", false, "只打印 BBR 配置")
	if err := flags.Parse(args); err != nil {
		return err
	}
	const settings = "net.core.default_qdisc=fq\nnet.ipv4.tcp_congestion_control=bbr\n"
	if *dryRun {
		fmt.Print(settings)
		return nil
	}
	if runtime.GOOS != "linux" {
		return errors.New("BBR 仅支持 Linux；请在目标服务器运行该命令")
	}
	file, err := os.CreateTemp("", "proxy-bbr-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.WriteString(settings); err != nil {
		_ = file.Close()
		return err
	}
	_ = file.Close()
	for _, args := range [][]string{{"install", "-m", "0644", file.Name(), "/etc/sysctl.d/99-proxy-yaml-tool-bbr.conf"}, {"sysctl", "--system"}} {
		command := exec.Command(args[0], args[1:]...)
		if os.Geteuid() != 0 {
			command = exec.Command("sudo", args...)
		}
		command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := command.Run(); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
