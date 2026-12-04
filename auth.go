package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	sessionCookie = "pyt_session"
	idleTimeout   = 30 * time.Minute
	absTimeout    = 12 * time.Hour
	argonMemory   = 64 * 1024
	argonTime     = 3
	argonThreads  = 2
	argonKeyLen   = 32
	argonSaltLen  = 16
)

type contextKey string

const (
	userContextKey    contextKey = "user"
	sessionContextKey contextKey = "session"
)

// ---- password hashing ----

// passwordSlots bounds concurrent Argon2 computations so unauthenticated
// login attempts cannot exhaust server memory.
var passwordSlots = make(chan struct{}, 2)

func hashPassword(password string) (string, error) {
	passwordSlots <- struct{}{}
	defer func() { <-passwordSlots }()
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

func verifyPassword(encoded, password string) bool {
	passwordSlots <- struct{}{}
	defer func() { <-passwordSlots }()
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" || parts[2] != "v=19" {
		return false
	}
	var memory, iterations uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &iterations, &threads); err != nil {
		return false
	}
	if memory == 0 || iterations == 0 || threads == 0 || memory > 256*1024 || iterations > 10 || threads > 16 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) == 0 {
		return false
	}
	key := argon2.IDKey([]byte(password), salt, iterations, memory, threads, uint32(len(expected)))
	return subtle.ConstantTimeCompare(key, expected) == 1
}

var (
	dummyHashOnce sync.Once
	dummyHash     string
)

// spendDummyHash makes unknown-user logins take roughly the same time as real
// ones, which limits username enumeration through timing.
func spendDummyHash(password string) {
	dummyHashOnce.Do(func() { dummyHash, _ = hashPassword("invalid-password-placeholder") })
	verifyPassword(dummyHash, password)
}

var commonPasswords = map[string]bool{
	"password": true, "password1": true, "password123": true, "12345678": true,
	"123456789": true, "1234567890": true, "qwerty123": true, "qwertyuiop": true,
	"abc123456": true, "admin12345": true, "letmein123": true, "iloveyou1": true,
	"1111111111": true, "0000000000": true, "changeme123": true, "welcome123": true,
}

func validateUsername(username string) error {
	if len(username) < 3 || len(username) > 32 {
		return errors.New("用户名长度需为 3–32 个字符")
	}
	for _, r := range username {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			continue
		}
		return errors.New("用户名只能包含字母、数字、下划线、短横线或点")
	}
	return nil
}

func validatePassword(password, username string) error {
	if strings.TrimSpace(password) == "" || len(password) < 10 {
		return errors.New("密码至少需要 10 个字符")
	}
	if len(password) > 128 {
		return errors.New("密码不能超过 128 个字符")
	}
	if strings.EqualFold(password, username) {
		return errors.New("密码不能与用户名相同")
	}
	if commonPasswords[strings.ToLower(password)] {
		return errors.New("该密码过于常见，请更换更复杂的密码")
	}
	return nil
}

func newSecret(bytes int) (string, error) {
	buf := make([]byte, bytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func generatePassword() (string, error) {
	// 18 random bytes rendered as base64url gives ~24 characters with no
	// ambiguous formatting requirements.
	return newSecret(18)
}

// ---- session helpers ----

func (a *application) cookieSecure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (a *application) setSessionCookie(w http.ResponseWriter, r *http.Request, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   a.cookieSecure(r),
		SameSite: http.SameSiteStrictMode,
		Expires:  expires,
		MaxAge:   int(time.Until(expires).Seconds()),
	})
}

func (a *application) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   a.cookieSecure(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
}

func (a *application) sessionFromRequest(r *http.Request, now time.Time) (*Session, *User) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" {
		return nil, nil
	}
	session := a.store.GetSession(tokenHash(cookie.Value), now, idleTimeout)
	if session == nil {
		return nil, nil
	}
	user := a.store.GetUser(session.UserID)
	if user == nil || user.Disabled {
		a.store.DeleteSession(session.TokenHash)
		return nil, nil
	}
	return session, user
}

func userFrom(r *http.Request) *User {
	user, _ := r.Context().Value(userContextKey).(*User)
	return user
}

func sessionFrom(r *http.Request) *Session {
	session, _ := r.Context().Value(sessionContextKey).(*Session)
	return session
}

func requestIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func unsafeMethod(method string) bool {
	return method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete
}

// ---- login rate limiting ----

type loginAttempt struct {
	failures    int
	lockedUntil time.Time
	last        time.Time
}

type loginLimiter struct {
	mu       sync.Mutex
	attempts map[string]*loginAttempt
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{attempts: map[string]*loginAttempt{}}
}

func (l *loginLimiter) locked(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.attempts[key]
	if entry == nil {
		return false, 0
	}
	if now.Sub(entry.last) > time.Hour {
		delete(l.attempts, key)
		return false, 0
	}
	if entry.lockedUntil.After(now) {
		return true, entry.lockedUntil.Sub(now)
	}
	return false, 0
}

func (l *loginLimiter) fail(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.attempts) > 5000 {
		for name, entry := range l.attempts {
			if now.Sub(entry.last) > time.Hour {
				delete(l.attempts, name)
			}
		}
	}
	entry := l.attempts[key]
	if entry == nil || now.Sub(entry.last) > time.Hour {
		entry = &loginAttempt{}
		l.attempts[key] = entry
	}
	entry.failures++
	entry.last = now
	if entry.failures >= 5 {
		penalty := time.Duration(1<<min(entry.failures-5, 5)) * 30 * time.Second
		if penalty > 15*time.Minute {
			penalty = 15 * time.Minute
		}
		entry.lockedUntil = now.Add(penalty)
	}
}

func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, key)
}

// ---- auth endpoints ----

func (a *application) registerAuth(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/auth/login", a.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", a.handleLogout)
	mux.HandleFunc("GET /api/session", a.handleSession)
	mux.HandleFunc("POST /api/auth/password", a.handleChangePassword)
	a.registerUserRoutes(mux)
}

func (a *application) handleLogin(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	username := strings.TrimSpace(request.Username)
	if len(username) > 64 {
		username = username[:64]
	}
	if len(request.Password) > 256 {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "用户名或密码错误"})
		return
	}
	ip := requestIP(r)
	key := ip + "|" + strings.ToLower(username)
	now := time.Now()
	if locked, wait := a.limiter.locked(key, now); locked {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "登录尝试过于频繁，请稍后再试"})
		return
	}
	user := a.store.FindUser(username)
	if user == nil {
		spendDummyHash(request.Password)
		a.limiter.fail(key, now)
		a.store.Audit(0, username, "login_failed", "用户不存在", ip)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "用户名或密码错误"})
		return
	}
	if !verifyPassword(user.PasswordHash, request.Password) {
		a.limiter.fail(key, now)
		a.store.Audit(user.ID, user.Username, "login_failed", "密码错误", ip)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "用户名或密码错误"})
		return
	}
	if user.Disabled {
		a.limiter.fail(key, now)
		a.store.Audit(user.ID, user.Username, "login_failed", "账号已禁用", ip)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "用户名或密码错误"})
		return
	}
	a.limiter.reset(key)
	token, err := newSecret(32)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法创建会话"})
		return
	}
	csrf, err := newSecret(32)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法创建会话"})
		return
	}
	expires := now.Add(absTimeout)
	if err := a.store.CreateSession(user.ID, tokenHash(token), csrf, now, expires); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法保存会话"})
		return
	}
	// Rotate away from any previous cookie for this browser.
	if previous, err := r.Cookie(sessionCookie); err == nil && previous.Value != "" {
		a.store.DeleteSession(tokenHash(previous.Value))
	}
	a.setSessionCookie(w, r, token, expires)
	a.store.Audit(user.ID, user.Username, "login", "", ip)
	writeJSON(w, http.StatusOK, map[string]any{"user": publicUser(user), "csrfToken": csrf})
}

func (a *application) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		a.store.DeleteSession(tokenHash(cookie.Value))
	}
	if user := userFrom(r); user != nil {
		a.store.Audit(user.ID, user.Username, "logout", "", requestIP(r))
	}
	a.clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *application) handleSession(w http.ResponseWriter, r *http.Request) {
	user, session := userFrom(r), sessionFrom(r)
	if user == nil || session == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "请先登录"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user":        publicUser(user),
		"csrfToken":   session.CSRF,
		"mihomoReady": a.checker.mihomoAvailable(),
	})
}

func (a *application) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	user, session := userFrom(r), sessionFrom(r)
	if user == nil || session == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "请先登录"})
		return
	}
	var request struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	if !verifyPassword(user.PasswordHash, request.CurrentPassword) {
		a.store.Audit(user.ID, user.Username, "password_change_failed", "当前密码错误", requestIP(r))
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "当前密码不正确"})
		return
	}
	if err := validatePassword(request.NewPassword, user.Username); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if verifyPassword(user.PasswordHash, request.NewPassword) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "新密码不能与当前密码相同"})
		return
	}
	hash, err := hashPassword(request.NewPassword)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法保存密码"})
		return
	}
	updated, err := a.store.UpdateUser(user.ID, func(next *User) error {
		next.PasswordHash = hash
		next.MustChangePassword = false
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法保存密码"})
		return
	}
	a.store.DeleteUserSessions(user.ID, session.TokenHash)
	a.store.Audit(user.ID, user.Username, "password_changed", "", requestIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"user": publicUser(updated)})
}

func publicUser(user *User) map[string]any {
	return map[string]any{
		"id":                 user.ID,
		"username":           user.Username,
		"role":               user.Role,
		"disabled":           user.Disabled,
		"mustChangePassword": user.MustChangePassword,
		"createdAt":          user.CreatedAt,
	}
}

// ---- user management (admin only) ----

func (a *application) requireAdmin(w http.ResponseWriter, r *http.Request) *User {
	user := userFrom(r)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "请先登录"})
		return nil
	}
	if user.Role != "admin" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "需要管理员权限"})
		return nil
	}
	return user
}

func (a *application) registerUserRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/users", func(w http.ResponseWriter, r *http.Request) {
		if a.requireAdmin(w, r) == nil {
			return
		}
		users := a.store.ListUsers()
		result := make([]map[string]any, 0, len(users))
		for _, user := range users {
			result = append(result, publicUser(user))
		}
		writeJSON(w, http.StatusOK, map[string]any{"users": result})
	})

	mux.HandleFunc("POST /api/users", func(w http.ResponseWriter, r *http.Request) {
		admin := a.requireAdmin(w, r)
		if admin == nil {
			return
		}
		var request struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Role     string `json:"role"`
		}
		if !decodeJSON(w, r, &request) {
			return
		}
		username := strings.TrimSpace(request.Username)
		if err := validateUsername(username); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		role := request.Role
		if role == "" {
			role = "user"
		}
		if role != "admin" && role != "user" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "角色只能是 admin 或 user"})
			return
		}
		password := request.Password
		generated := false
		if password == "" {
			var err error
			password, err = generatePassword()
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法生成密码"})
				return
			}
			generated = true
		}
		if err := validatePassword(password, username); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		hash, err := hashPassword(password)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法保存密码"})
			return
		}
		user, err := a.store.CreateUser(username, hash, role, true)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		a.store.Audit(admin.ID, admin.Username, "user_created", username+" ("+role+")", requestIP(r))
		response := map[string]any{"user": publicUser(user)}
		if generated {
			response["password"] = password
		}
		writeJSON(w, http.StatusCreated, response)
	})

	mux.HandleFunc("PATCH /api/users/{id}", func(w http.ResponseWriter, r *http.Request) {
		admin := a.requireAdmin(w, r)
		if admin == nil {
			return
		}
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "用户 ID 无效"})
			return
		}
		var request struct {
			Role     *string `json:"role"`
			Disabled *bool   `json:"disabled"`
		}
		if !decodeJSON(w, r, &request) {
			return
		}
		target := a.store.GetUser(id)
		if target == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "用户不存在"})
			return
		}
		if request.Role != nil && *request.Role != "admin" && *request.Role != "user" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "角色只能是 admin 或 user"})
			return
		}
		if target.ID == admin.ID && request.Role != nil && *request.Role != "admin" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "不能取消自己的管理员权限"})
			return
		}
		if target.ID == admin.ID && request.Disabled != nil && *request.Disabled {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "不能禁用当前登录的账号"})
			return
		}
		if target.Role == "admin" && !target.Disabled && a.store.ActiveAdminCount() <= 1 {
			demote := request.Role != nil && *request.Role != "admin"
			disable := request.Disabled != nil && *request.Disabled
			if demote || disable {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "至少需要保留一个可用的管理员"})
				return
			}
		}
		updated, err := a.store.UpdateUser(id, func(next *User) error {
			if request.Role != nil {
				next.Role = *request.Role
			}
			if request.Disabled != nil {
				next.Disabled = *request.Disabled
			}
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if request.Disabled != nil && *request.Disabled {
			a.store.DeleteUserSessions(id, "")
		}
		a.store.Audit(admin.ID, admin.Username, "user_updated", updated.Username, requestIP(r))
		writeJSON(w, http.StatusOK, map[string]any{"user": publicUser(updated)})
	})

	mux.HandleFunc("POST /api/users/{id}/reset-password", func(w http.ResponseWriter, r *http.Request) {
		admin := a.requireAdmin(w, r)
		if admin == nil {
			return
		}
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "用户 ID 无效"})
			return
		}
		var request struct {
			Password string `json:"password"`
		}
		if r.ContentLength > 0 && !decodeJSON(w, r, &request) {
			return
		}
		target := a.store.GetUser(id)
		if target == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "用户不存在"})
			return
		}
		password := request.Password
		generated := false
		if password == "" {
			password, err = generatePassword()
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法生成密码"})
				return
			}
			generated = true
		}
		if err := validatePassword(password, target.Username); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		hash, err := hashPassword(password)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法保存密码"})
			return
		}
		if _, err := a.store.UpdateUser(id, func(next *User) error {
			next.PasswordHash = hash
			next.MustChangePassword = true
			return nil
		}); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法保存密码"})
			return
		}
		a.store.DeleteUserSessions(id, "")
		a.store.Audit(admin.ID, admin.Username, "password_reset", target.Username, requestIP(r))
		response := map[string]any{"ok": true}
		if generated {
			response["password"] = password
		}
		writeJSON(w, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /api/users/{id}", func(w http.ResponseWriter, r *http.Request) {
		admin := a.requireAdmin(w, r)
		if admin == nil {
			return
		}
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "用户 ID 无效"})
			return
		}
		if id == admin.ID {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "不能删除当前登录的账号"})
			return
		}
		target := a.store.GetUser(id)
		if target == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "用户不存在"})
			return
		}
		if target.Role == "admin" && target.Disabled == false && a.store.ActiveAdminCount() <= 1 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "至少需要保留一个管理员"})
			return
		}
		for _, sub := range a.store.ListSubscriptions(id, false) {
			if sub.OwnerID == id {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "该用户仍有订阅，请先删除或转移订阅"})
				return
			}
		}
		if err := a.store.DeleteUser(id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		a.store.Audit(admin.ID, admin.Username, "user_deleted", target.Username, requestIP(r))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /api/audit", func(w http.ResponseWriter, r *http.Request) {
		if a.requireAdmin(w, r) == nil {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"entries": a.store.AuditLog(200)})
	})
}
