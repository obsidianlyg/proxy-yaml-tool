package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

type managementTest struct {
	app    *application
	server *httptest.Server
	store  *Store
}

func newManagementTest(t *testing.T) *managementTest {
	t.Helper()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hash, err := hashPassword("Admin-Password-123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateUser("admin", hash, "admin", false); err != nil {
		t.Fatal(err)
	}
	app := &application{templatePath: "does-not-exist.yaml", token: "legacy", store: store, limiter: newLoginLimiter()}
	app.checker = newCheckManager(app)
	server := httptest.NewServer(app.handler())
	t.Cleanup(server.Close)
	return &managementTest{app: app, server: server, store: store}
}

func newClient(t *testing.T) *http.Client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, Timeout: 5 * time.Second}
}

type apiResponse struct {
	status int
	body   []byte
	header http.Header
}

func request(t *testing.T, client *http.Client, method, url, csrf string, payload any) apiResponse {
	t.Helper()
	var reader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return apiResponse{status: resp.StatusCode, body: body, header: resp.Header}
}

func login(t *testing.T, server *httptest.Server, client *http.Client, username, password string) (string, map[string]any) {
	t.Helper()
	resp := request(t, client, http.MethodPost, server.URL+"/api/auth/login", "", map[string]any{"username": username, "password": password})
	if resp.status != http.StatusOK {
		t.Fatalf("login failed: %d %s", resp.status, resp.body)
	}
	var data map[string]any
	if err := json.Unmarshal(resp.body, &data); err != nil {
		t.Fatal(err)
	}
	return data["csrfToken"].(string), data
}

func TestProductionAuthAndNoRegistration(t *testing.T) {
	mt := newManagementTest(t)
	client := newClient(t)

	if resp := request(t, client, http.MethodGet, mt.server.URL+"/api/subscriptions", "", nil); resp.status != http.StatusUnauthorized {
		t.Fatalf("unauthorized API returned %d", resp.status)
	}
	if resp := request(t, client, http.MethodGet, mt.server.URL+"/", "", nil); resp.status != http.StatusOK {
		// Client follows redirects, so the login page must be what we receive.
		t.Fatalf("root returned %d", resp.status)
	} else if !bytes.Contains(resp.body, []byte("登录")) {
		t.Fatal("unauthenticated root did not render the login page")
	}
	csrf, data := login(t, mt.server, client, "admin", "Admin-Password-123")
	if csrf == "" || data["user"] == nil {
		t.Fatal("login did not return csrf token or user")
	}
	if resp := request(t, client, http.MethodPost, mt.server.URL+"/api/auth/register", csrf, map[string]any{"username": "x", "password": "AAAAAAAAAA1"}); resp.status != http.StatusNotFound && resp.status != http.StatusMethodNotAllowed {
		t.Fatalf("registration endpoint should not exist, got %d", resp.status)
	}
	if resp := request(t, client, http.MethodPost, mt.server.URL+"/api/subscriptions", "", map[string]any{"name": "no-csrf"}); resp.status != http.StatusForbidden {
		t.Fatalf("missing CSRF token accepted: %d", resp.status)
	}
	if resp := request(t, client, http.MethodGet, mt.server.URL+"/api/session", "", nil); resp.status != http.StatusOK {
		t.Fatalf("session endpoint failed: %d %s", resp.status, resp.body)
	}
	raw, err := os.ReadFile(mt.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("Admin-Password-123")) {
		t.Fatal("plaintext password found in state file")
	}
	if !bytes.Contains(raw, []byte("$argon2id$")) {
		t.Fatal("argon2id hash missing from state file")
	}
}

func TestSubscriptionAndNodeLifecycle(t *testing.T) {
	mt := newManagementTest(t)
	client := newClient(t)
	csrf, _ := login(t, mt.server, client, "admin", "Admin-Password-123")

	created := request(t, client, http.MethodPost, mt.server.URL+"/api/subscriptions", csrf, map[string]any{"name": "我的订阅"})
	if created.status != http.StatusCreated {
		t.Fatalf("create subscription failed: %d %s", created.status, created.body)
	}
	var createdBody struct {
		Subscription struct {
			ID   int64             `json:"id"`
			URLs map[string]string `json:"urls"`
		} `json:"subscription"`
	}
	_ = json.Unmarshal(created.body, &createdBody)
	subID := createdBody.Subscription.ID
	if subID == 0 {
		t.Fatal("subscription id missing")
	}

	added := request(t, client, http.MethodPost, fmt.Sprintf("%s/api/subscriptions/%d/nodes", mt.server.URL, subID), csrf, map[string]any{
		"links": "tuic://uuid:password@node.example:443#节点A\ntrojan://pass@node2.example:443?security=tls&sni=node2.example#节点B",
	})
	if added.status != http.StatusOK {
		t.Fatalf("add nodes failed: %d %s", added.status, added.body)
	}
	var addedBody struct {
		Added int `json:"added"`
		Total int `json:"total"`
	}
	_ = json.Unmarshal(added.body, &addedBody)
	if addedBody.Added != 2 || addedBody.Total != 2 {
		t.Fatalf("unexpected add result: %s", added.body)
	}

	public := request(t, client, http.MethodGet, createdBody.Subscription.URLs["clash"], "", nil)
	if public.status != http.StatusOK || !bytes.Contains(public.body, []byte("节点A")) || !bytes.Contains(public.body, []byte("节点B")) {
		t.Fatalf("public subscription unavailable: %d", public.status)
	}
	txt := request(t, client, http.MethodGet, createdBody.Subscription.URLs["v2ray"], "", nil)
	decoded, err := base64.StdEncoding.DecodeString(string(txt.body))
	if err != nil || !bytes.Contains(decoded, []byte("tuic://uuid")) {
		t.Fatalf("v2ray subscription is not a valid base64 link list: %s", txt.body)
	}

	detail := request(t, client, http.MethodGet, fmt.Sprintf("%s/api/subscriptions/%d", mt.server.URL, subID), "", nil)
	var detailBody struct {
		Subscription struct {
			Nodes []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
			} `json:"nodes"`
		} `json:"subscription"`
	}
	_ = json.Unmarshal(detail.body, &detailBody)
	if len(detailBody.Subscription.Nodes) != 2 {
		t.Fatal("node list missing")
	}
	firstID := detailBody.Subscription.Nodes[0].ID

	renamed := request(t, client, http.MethodPatch, fmt.Sprintf("%s/api/subscriptions/%d/nodes/%d", mt.server.URL, subID, firstID), csrf, map[string]any{"name": "改名后的节点"})
	if renamed.status != http.StatusOK {
		t.Fatalf("rename failed: %d %s", renamed.status, renamed.body)
	}
	public = request(t, client, http.MethodGet, createdBody.Subscription.URLs["clash"], "", nil)
	if !bytes.Contains(public.body, []byte("改名后的节点")) {
		t.Fatal("renamed node not reflected in public subscription")
	}

	deleted := request(t, client, http.MethodDelete, fmt.Sprintf("%s/api/subscriptions/%d/nodes/%d", mt.server.URL, subID, firstID), csrf, nil)
	if deleted.status != http.StatusOK {
		t.Fatalf("delete node failed: %d %s", deleted.status, deleted.body)
	}
	public = request(t, client, http.MethodGet, createdBody.Subscription.URLs["clash"], "", nil)
	if bytes.Contains(public.body, []byte("改名后的节点")) {
		t.Fatal("deleted node still present")
	}

	disabled := request(t, client, http.MethodPatch, fmt.Sprintf("%s/api/subscriptions/%d", mt.server.URL, subID), csrf, map[string]any{"enabled": false})
	if disabled.status != http.StatusOK {
		t.Fatalf("disable failed: %d", disabled.status)
	}
	if resp := request(t, client, http.MethodGet, createdBody.Subscription.URLs["clash"], "", nil); resp.status != http.StatusNotFound {
		t.Fatalf("disabled subscription still served: %d", resp.status)
	}

	oldURL := createdBody.Subscription.URLs["clash"]
	tokenReset := request(t, client, http.MethodPost, fmt.Sprintf("%s/api/subscriptions/%d/token", mt.server.URL, subID), csrf, nil)
	if tokenReset.status != http.StatusOK {
		t.Fatalf("token reset failed: %d", tokenReset.status)
	}
	if resp := request(t, client, http.MethodGet, oldURL, "", nil); resp.status != http.StatusNotFound {
		t.Fatalf("old token still served: %d", resp.status)
	}
}

func TestUserManagementAndForcedPasswordChange(t *testing.T) {
	mt := newManagementTest(t)
	adminClient := newClient(t)
	adminCSRF, _ := login(t, mt.server, adminClient, "admin", "Admin-Password-123")

	created := request(t, adminClient, http.MethodPost, mt.server.URL+"/api/users", adminCSRF, map[string]any{"username": "operator", "password": "Operator-Password-123", "role": "user"})
	if created.status != http.StatusCreated {
		t.Fatalf("create user failed: %d %s", created.status, created.body)
	}
	var createdBody struct {
		User struct {
			ID int64 `json:"id"`
		} `json:"user"`
	}
	_ = json.Unmarshal(created.body, &createdBody)

	userClient := newClient(t)
	userCSRF, _ := login(t, mt.server, userClient, "operator", "Operator-Password-123")
	blocked := request(t, userClient, http.MethodGet, mt.server.URL+"/api/subscriptions", "", nil)
	if blocked.status != http.StatusForbidden || !bytes.Contains(blocked.body, []byte("password_change_required")) {
		t.Fatalf("forced password change not enforced: %d %s", blocked.status, blocked.body)
	}
	changed := request(t, userClient, http.MethodPost, mt.server.URL+"/api/auth/password", userCSRF, map[string]any{"currentPassword": "Operator-Password-123", "newPassword": "Operator-Password-456"})
	if changed.status != http.StatusOK {
		t.Fatalf("change password failed: %d %s", changed.status, changed.body)
	}
	if resp := request(t, userClient, http.MethodGet, mt.server.URL+"/api/subscriptions", "", nil); resp.status != http.StatusOK {
		t.Fatalf("user still blocked after password change: %d", resp.status)
	}
	if resp := request(t, userClient, http.MethodGet, mt.server.URL+"/api/users", "", nil); resp.status != http.StatusForbidden {
		t.Fatalf("non-admin accessed user list: %d", resp.status)
	}

	reset := request(t, adminClient, http.MethodPost, fmt.Sprintf("%s/api/users/%d/reset-password", mt.server.URL, createdBody.User.ID), adminCSRF, map[string]any{})
	if reset.status != http.StatusOK || !bytes.Contains(reset.body, []byte("password")) {
		t.Fatalf("reset password failed: %d %s", reset.status, reset.body)
	}
	if resp := request(t, userClient, http.MethodGet, mt.server.URL+"/api/session", "", nil); resp.status != http.StatusUnauthorized {
		t.Fatalf("old session survived password reset: %d", resp.status)
	}
	if resp := request(t, adminClient, http.MethodDelete, fmt.Sprintf("%s/api/users/%d", mt.server.URL, 1), adminCSRF, nil); resp.status != http.StatusBadRequest {
		t.Fatalf("self deletion should be rejected: %d", resp.status)
	}
}

func TestTCPNodeCheckJob(t *testing.T) {
	mt := newManagementTest(t)
	client := newClient(t)
	csrf, _ := login(t, mt.server, client, "admin", "Admin-Password-123")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port

	created := request(t, client, http.MethodPost, mt.server.URL+"/api/subscriptions", csrf, map[string]any{"name": "检测订阅"})
	var createdBody struct {
		Subscription struct {
			ID int64 `json:"id"`
		} `json:"subscription"`
	}
	_ = json.Unmarshal(created.body, &createdBody)
	subID := createdBody.Subscription.ID
	nodeYAML := fmt.Sprintf("proxies:\n  - name: 本地节点\n    type: ss\n    server: 127.0.0.1\n    port: %d\n    cipher: aes-128-gcm\n    password: test-password\n", port)
	added := request(t, client, http.MethodPost, fmt.Sprintf("%s/api/subscriptions/%d/nodes", mt.server.URL, subID), csrf, map[string]any{"nodesYaml": nodeYAML})
	if added.status != http.StatusOK {
		t.Fatalf("add check node failed: %d %s", added.status, added.body)
	}

	started := request(t, client, http.MethodPost, fmt.Sprintf("%s/api/subscriptions/%d/check", mt.server.URL, subID), csrf, nil)
	if started.status != http.StatusAccepted {
		t.Fatalf("start check failed: %d %s", started.status, started.body)
	}
	var startedBody struct {
		Job struct {
			ID string `json:"id"`
		} `json:"job"`
	}
	_ = json.Unmarshal(started.body, &startedBody)
	if startedBody.Job.ID == "" {
		t.Fatal("job id missing")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		job := request(t, client, http.MethodGet, mt.server.URL+"/api/jobs/"+startedBody.Job.ID, "", nil)
		var jobBody struct {
			Job struct {
				Running bool `json:"running"`
				Done    int  `json:"done"`
			} `json:"job"`
		}
		_ = json.Unmarshal(job.body, &jobBody)
		if !jobBody.Job.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("check job did not finish")
		}
		time.Sleep(50 * time.Millisecond)
	}
	detail := request(t, client, http.MethodGet, fmt.Sprintf("%s/api/subscriptions/%d", mt.server.URL, subID), "", nil)
	if !bytes.Contains(detail.body, []byte("\"status\":\"ok\"")) {
		t.Fatalf("node check result missing: %s", detail.body)
	}
}
