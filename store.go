package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const stateVersion = 1

// User is an account. PasswordHash is an Argon2id encoded hash; plaintext
// passwords are never stored or written to disk.
type User struct {
	ID                 int64     `json:"id"`
	Username           string    `json:"username"`
	PasswordHash       string    `json:"passwordHash"`
	Role               string    `json:"role"`
	Disabled           bool      `json:"disabled"`
	MustChangePassword bool      `json:"mustChangePassword"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

// Session is a server-side session. Only the SHA-256 hash of the cookie token
// is persisted, so a leaked state file cannot be replayed as a live session.
type Session struct {
	TokenHash string    `json:"tokenHash"`
	UserID    int64     `json:"userId"`
	CSRF      string    `json:"csrf"`
	CreatedAt time.Time `json:"createdAt"`
	LastSeen  time.Time `json:"lastSeen"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type CheckResult struct {
	Status    string    `json:"status"`
	Level     string    `json:"level"`
	TCPMs     int64     `json:"tcpMs"`
	ProxyMs   int64     `json:"proxyMs"`
	SpeedMbps float64   `json:"speedMbps"`
	CheckedAt time.Time `json:"checkedAt"`
	Error     string    `json:"error,omitempty"`
}

type Node struct {
	ID        int64        `json:"id"`
	Name      string       `json:"name"`
	Protocol  string       `json:"protocol"`
	Server    string       `json:"server"`
	Port      int          `json:"port"`
	Transport string       `json:"transport"`
	Proxy     Proxy        `json:"proxy"`
	Check     *CheckResult `json:"check,omitempty"`
	CreatedAt time.Time    `json:"createdAt"`
	UpdatedAt time.Time    `json:"updatedAt"`
}

type Subscription struct {
	ID        int64     `json:"id"`
	OwnerID   int64     `json:"ownerId"`
	Name      string    `json:"name"`
	Token     string    `json:"token"`
	Enabled   bool      `json:"enabled"`
	Template  string    `json:"template"`
	Nodes     []*Node   `json:"nodes"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type AuditEntry struct {
	ID       int64     `json:"id"`
	At       time.Time `json:"at"`
	UserID   int64     `json:"userId"`
	Username string    `json:"username"`
	Action   string    `json:"action"`
	Detail   string    `json:"detail"`
	IP       string    `json:"ip"`
}

type CheckSettings struct {
	AutoCheck      bool      `json:"autoCheck"`
	IntervalMin    int       `json:"intervalMinutes"`
	TimeoutSeconds int       `json:"timeoutSeconds"`
	Concurrency    int       `json:"concurrency"`
	SpeedTest      bool      `json:"speedTest"`
	SpeedBytes     int64     `json:"speedBytes"`
	TestURL        string    `json:"testUrl"`
	SpeedURL       string    `json:"speedUrl"`
	LastAutoCheck  time.Time `json:"lastAutoCheck"`
}

type storeData struct {
	Version       int             `json:"version"`
	Users         []*User         `json:"users"`
	Sessions      []*Session      `json:"sessions"`
	Subscriptions []*Subscription `json:"subscriptions"`
	Settings      CheckSettings   `json:"settings"`
	Audit         []AuditEntry    `json:"audit"`
	NextUserID    int64           `json:"nextUserId"`
	NextSubID     int64           `json:"nextSubId"`
	NextNodeID    int64           `json:"nextNodeId"`
	NextAuditID   int64           `json:"nextAuditId"`
}

// Store persists all mutable state in one JSON document. A single lock and
// atomic rename keep the file consistent without requiring CGO or a database.
type Store struct {
	mu   sync.RWMutex
	path string
	data storeData
}

func defaultSettings() CheckSettings {
	return CheckSettings{
		AutoCheck:      false,
		IntervalMin:    15,
		TimeoutSeconds: 8,
		Concurrency:    4,
		SpeedTest:      true,
		SpeedBytes:     5 << 20,
		TestURL:        "https://www.gstatic.com/generate_204",
		SpeedURL:       "https://speed.cloudflare.com/__down?bytes=%d",
	}
}

// OpenStore loads (or creates) the state file inside dir.
func OpenStore(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("数据目录不能为空")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建数据目录失败：%w", err)
	}
	s := &Store{path: filepath.Join(dir, "state.json")}
	s.data = storeData{Version: stateVersion, Settings: defaultSettings(), NextUserID: 1, NextSubID: 1, NextNodeID: 1, NextAuditID: 1}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取数据文件失败：%w", err)
	}
	if err := json.Unmarshal(raw, &s.data); err != nil {
		return nil, fmt.Errorf("数据文件损坏（%s）：%w", s.path, err)
	}
	if s.data.Version != stateVersion {
		return nil, fmt.Errorf("数据文件版本不受支持：%d", s.data.Version)
	}
	if s.data.Settings.IntervalMin <= 0 {
		s.data.Settings = defaultSettings()
	}
	if s.data.NextUserID == 0 {
		s.data.NextUserID = 1
	}
	if s.data.NextSubID == 0 {
		s.data.NextSubID = 1
	}
	if s.data.NextNodeID == 0 {
		s.data.NextNodeID = 1
	}
	if s.data.NextAuditID == 0 {
		s.data.NextAuditID = 1
	}
	return s, nil
}

func (s *Store) Path() string { return s.path }

func (s *Store) saveLocked() error {
	s.data.Version = stateVersion
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	file, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer os.Remove(temp)
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(raw); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp, s.path); err != nil {
		return err
	}
	return os.Chmod(s.path, 0o600)
}

func cloneJSON[T any](value T) T {
	var out T
	raw, _ := json.Marshal(value)
	_ = json.Unmarshal(raw, &out)
	return out
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ---- users ----

func (s *Store) UserCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.data.Users)
}

func (s *Store) ListUsers() []*User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	users := make([]*User, 0, len(s.data.Users))
	for _, user := range s.data.Users {
		users = append(users, cloneJSON(user))
	}
	sort.Slice(users, func(i, j int) bool { return users[i].ID < users[j].ID })
	return users
}

func (s *Store) GetUser(id int64) *User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, user := range s.data.Users {
		if user.ID == id {
			return cloneJSON(user)
		}
	}
	return nil
}

func (s *Store) FindUser(username string) *User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, user := range s.data.Users {
		if strings.EqualFold(user.Username, username) {
			return cloneJSON(user)
		}
	}
	return nil
}

func (s *Store) CreateUser(username, passwordHash, role string, mustChange bool) (*User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, user := range s.data.Users {
		if strings.EqualFold(user.Username, username) {
			return nil, errors.New("用户名已存在")
		}
	}
	now := time.Now()
	user := &User{ID: s.data.NextUserID, Username: username, PasswordHash: passwordHash, Role: role, MustChangePassword: mustChange, CreatedAt: now, UpdatedAt: now}
	s.data.NextUserID++
	s.data.Users = append(s.data.Users, user)
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return cloneJSON(user), nil
}

// UpdateUser mutates a copy and persists only when fn succeeds.
func (s *Store) UpdateUser(id int64, fn func(*User) error) (*User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, user := range s.data.Users {
		if user.ID != id {
			continue
		}
		next := cloneJSON(user)
		if err := fn(next); err != nil {
			return nil, err
		}
		next.UpdatedAt = time.Now()
		*user = *next
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return cloneJSON(user), nil
	}
	return nil, errors.New("用户不存在")
}

func (s *Store) DeleteUser(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for index, user := range s.data.Users {
		if user.ID != id {
			continue
		}
		s.data.Users = append(s.data.Users[:index], s.data.Users[index+1:]...)
		sessions := s.data.Sessions[:0]
		for _, session := range s.data.Sessions {
			if session.UserID != id {
				sessions = append(sessions, session)
			}
		}
		s.data.Sessions = sessions
		return s.saveLocked()
	}
	return errors.New("用户不存在")
}

func (s *Store) ActiveAdminCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	count := 0
	for _, user := range s.data.Users {
		if user.Role == "admin" && !user.Disabled {
			count++
		}
	}
	return count
}

// ---- sessions ----

func (s *Store) CreateSession(userID int64, hash, csrf string, now time.Time, expires time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Sessions = append(s.data.Sessions, &Session{TokenHash: hash, UserID: userID, CSRF: csrf, CreatedAt: now, LastSeen: now, ExpiresAt: expires})
	return s.saveLocked()
}

// GetSession returns a live session and refreshes its idle timestamp.
func (s *Store) GetSession(hash string, now time.Time, idle time.Duration) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for index := 0; index < len(s.data.Sessions); index++ {
		session := s.data.Sessions[index]
		if session.ExpiresAt.Before(now) || now.Sub(session.LastSeen) > idle {
			s.data.Sessions = append(s.data.Sessions[:index], s.data.Sessions[index+1:]...)
			index--
			changed = true
			continue
		}
		if session.TokenHash == hash {
			if now.Sub(session.LastSeen) > time.Minute {
				session.LastSeen = now
				changed = true
			}
			out := cloneJSON(session)
			if changed {
				_ = s.saveLocked()
			}
			return out
		}
	}
	if changed {
		_ = s.saveLocked()
	}
	return nil
}

func (s *Store) DeleteSession(hash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for index, session := range s.data.Sessions {
		if session.TokenHash == hash {
			s.data.Sessions = append(s.data.Sessions[:index], s.data.Sessions[index+1:]...)
			_ = s.saveLocked()
			return
		}
	}
}

func (s *Store) DeleteUserSessions(userID int64, exceptHash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.data.Sessions[:0]
	for _, session := range s.data.Sessions {
		if session.UserID == userID && session.TokenHash != exceptHash {
			continue
		}
		kept = append(kept, session)
	}
	s.data.Sessions = kept
	_ = s.saveLocked()
}

func (s *Store) CleanupSessions(now time.Time, idle time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.data.Sessions[:0]
	for _, session := range s.data.Sessions {
		if session.ExpiresAt.Before(now) || now.Sub(session.LastSeen) > idle {
			continue
		}
		kept = append(kept, session)
	}
	if len(kept) != len(s.data.Sessions) {
		s.data.Sessions = kept
		_ = s.saveLocked()
	}
}

// ---- subscriptions ----

func (s *Store) ListSubscriptions(ownerID int64, all bool) []*Subscription {
	s.mu.RLock()
	defer s.mu.RUnlock()
	subs := make([]*Subscription, 0, len(s.data.Subscriptions))
	for _, sub := range s.data.Subscriptions {
		if all || sub.OwnerID == ownerID {
			subs = append(subs, cloneJSON(sub))
		}
	}
	sort.Slice(subs, func(i, j int) bool { return subs[i].ID < subs[j].ID })
	return subs
}

func (s *Store) GetSubscription(id int64) *Subscription {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sub := range s.data.Subscriptions {
		if sub.ID == id {
			return cloneJSON(sub)
		}
	}
	return nil
}

func (s *Store) CreateSubscription(ownerID int64, name, token, template string) (*Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sub := range s.data.Subscriptions {
		if sub.OwnerID == ownerID && strings.EqualFold(sub.Name, name) {
			return nil, errors.New("订阅名称已存在")
		}
	}
	now := time.Now()
	sub := &Subscription{ID: s.data.NextSubID, OwnerID: ownerID, Name: name, Token: token, Enabled: true, Template: template, Nodes: []*Node{}, CreatedAt: now, UpdatedAt: now}
	s.data.NextSubID++
	s.data.Subscriptions = append(s.data.Subscriptions, sub)
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return cloneJSON(sub), nil
}

// UpdateSubscription mutates a copy; allocNodeID is safe to call inside fn.
func (s *Store) UpdateSubscription(id int64, fn func(*Subscription, func() int64) error) (*Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sub := range s.data.Subscriptions {
		if sub.ID != id {
			continue
		}
		next := cloneJSON(sub)
		alloc := func() int64 {
			value := s.data.NextNodeID
			s.data.NextNodeID++
			return value
		}
		if err := fn(next, alloc); err != nil {
			return nil, err
		}
		next.UpdatedAt = time.Now()
		*sub = *next
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return cloneJSON(sub), nil
	}
	return nil, errors.New("订阅不存在")
}

func (s *Store) DeleteSubscription(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for index, sub := range s.data.Subscriptions {
		if sub.ID == id {
			s.data.Subscriptions = append(s.data.Subscriptions[:index], s.data.Subscriptions[index+1:]...)
			return s.saveLocked()
		}
	}
	return errors.New("订阅不存在")
}

// ApplyChecks stores a batch of check results for one subscription and writes
// the state file once, avoiding one full-state write per node on large jobs.
func (s *Store) ApplyChecks(subID int64, results map[int64]CheckResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sub := range s.data.Subscriptions {
		if sub.ID != subID {
			continue
		}
		changed := false
		for _, node := range sub.Nodes {
			result, ok := results[node.ID]
			if !ok {
				continue
			}
			copy := result
			node.Check = &copy
			node.UpdatedAt = time.Now()
			changed = true
		}
		if changed {
			_ = s.saveLocked()
		}
		return
	}
}

// ---- settings / audit ----

func (s *Store) Settings() CheckSettings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.Settings
}

func (s *Store) UpdateSettings(fn func(*CheckSettings) error) (CheckSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.data.Settings
	if err := fn(&next); err != nil {
		return s.data.Settings, err
	}
	s.data.Settings = next
	if err := s.saveLocked(); err != nil {
		return s.data.Settings, err
	}
	return next, nil
}

func (s *Store) Audit(userID int64, username, action, detail, ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := AuditEntry{ID: s.data.NextAuditID, At: time.Now(), UserID: userID, Username: username, Action: action, Detail: detail, IP: ip}
	s.data.NextAuditID++
	s.data.Audit = append(s.data.Audit, entry)
	if len(s.data.Audit) > 1000 {
		s.data.Audit = s.data.Audit[len(s.data.Audit)-1000:]
	}
	_ = s.saveLocked()
}

func (s *Store) AuditLog(limit int) []AuditEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > len(s.data.Audit) {
		limit = len(s.data.Audit)
	}
	entries := make([]AuditEntry, 0, limit)
	for index := len(s.data.Audit) - 1; index >= 0 && len(entries) < limit; index-- {
		entries = append(entries, s.data.Audit[index])
	}
	return entries
}
