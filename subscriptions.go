package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

func encodeYAML(doc *yaml.Node) (string, error) {
	var buffer bytes.Buffer
	encoder := yaml.NewEncoder(&buffer)
	encoder.SetIndent(2)
	if err := encoder.Encode(doc); err != nil {
		return "", errors.New("生成 YAML 失败")
	}
	_ = encoder.Close()
	return buffer.String(), nil
}

// cleanTemplate removes every node from a template while also cleaning proxy
// group and rule references, so the stored template can be rendered with the
// managed node list later.
func cleanTemplate(input string) (string, error) {
	if strings.TrimSpace(input) == "" {
		input = blankTemplate
	}
	current := input
	for {
		doc, root, err := parseTemplate(current)
		if err != nil {
			return "", err
		}
		proxies := field(root, "proxies")
		if proxies == nil || len(proxies.Content) == 0 {
			return encodeYAML(doc)
		}
		if len(proxies.Content) > 500 {
			return "", errors.New("模板中的节点过多，请先清空 proxies 后再创建订阅")
		}
		index := 0
		result, err := deleteYAML(current, &index)
		if err != nil {
			return "", fmt.Errorf("模板中的节点无法自动清理，请先将 proxies 清空：%w", err)
		}
		current = result.YAML
	}
}

func nodeTransport(p Proxy) string {
	transport := first(text(p["network"]), "tcp")
	if text(p["type"]) == "tuic" || text(p["type"]) == "hysteria2" {
		transport = "udp / quic"
	}
	if object(p["ws-opts"])["v2ray-http-upgrade"] == true {
		transport = "httpupgrade"
	}
	return transport
}

func nodeFromProxy(p Proxy) *Node {
	port, _ := portNumber(p["port"])
	return &Node{
		Name:      text(p["name"]),
		Protocol:  text(p["type"]),
		Server:    text(p["server"]),
		Port:      port,
		Transport: nodeTransport(p),
		Proxy:     p,
	}
}

func parseNodes(yamlText string) ([]*Node, error) {
	_, root, err := parseTemplate(yamlText)
	if err != nil {
		return nil, err
	}
	nodes := make([]*Node, 0)
	for _, item := range nodesOf(field(root, "proxies")) {
		p, err := proxyFromNode(item)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, nodeFromProxy(p))
	}
	return nodes, nil
}

// templateFromRendered keeps every non-node section (groups, rules, DNS,
// settings) from a rendered subscription and clears proxies again.
func templateFromRendered(yamlText string) (string, error) {
	doc, root, err := parseTemplate(yamlText)
	if err != nil {
		return "", err
	}
	if proxies := field(root, "proxies"); proxies != nil {
		proxies.Content = nil
	}
	return encodeYAML(doc)
}

// renderSubscription produces the final Mihomo YAML for a subscription.
func renderSubscription(sub *Subscription) (string, error) {
	doc, root, err := parseTemplate(sub.Template)
	if err != nil {
		return "", err
	}
	proxies := field(root, "proxies")
	if proxies == nil {
		proxies = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		setField(root, "proxies", proxies)
	}
	proxies.Content = nil
	occupied := map[string]bool{"DIRECT": true, "REJECT": true, "REJECT-DROP": true, "PASS": true, "COMPATIBLE": true, "GLOBAL": true}
	groupNames := map[string]bool{}
	for _, group := range nodesOf(field(root, "proxy-groups")) {
		name := nodeText(field(group, "name"))
		if name == "" {
			return "", errors.New("模板代理组名称不能为空")
		}
		if groupNames[name] {
			return "", errors.New("模板代理组名称重复：" + name)
		}
		groupNames[name] = true
		occupied[name] = true
	}
	for _, node := range sub.Nodes {
		name := text(node.Proxy["name"])
		if name == "" {
			return "", errors.New("存在名称为空的节点，请重新导入")
		}
		if occupied[name] {
			return "", fmt.Errorf("节点名称与代理组或其他节点重复：%s", name)
		}
		occupied[name] = true
		encoded := &yaml.Node{}
		if err := encoded.Encode(node.Proxy); err != nil {
			return "", errors.New("节点无法转换为 YAML")
		}
		proxies.Content = append(proxies.Content, encoded)
	}
	valid := map[string]bool{}
	for name := range occupied {
		valid[name] = true
	}
	// Keep references to groups and built-ins, drop stale node references, and
	// append every managed node to groups that define a proxies list.
	for _, group := range nodesOf(field(root, "proxy-groups")) {
		list := field(group, "proxies")
		if list == nil {
			continue
		}
		seen := map[string]bool{}
		var kept []*yaml.Node
		for _, entry := range list.Content {
			if entry.Kind != yaml.ScalarNode || seen[entry.Value] || !valid[entry.Value] {
				continue
			}
			seen[entry.Value] = true
			kept = append(kept, entry)
		}
		for _, node := range sub.Nodes {
			name := text(node.Proxy["name"])
			if !seen[name] {
				kept = append(kept, scalar(name))
				seen[name] = true
			}
		}
		list.Content = kept
	}
	return encodeYAML(doc)
}

func mergeNodeState(nodes []*Node, previous []*Node, alloc func() int64) {
	byIdentity := map[string]*Node{}
	for _, old := range previous {
		key, err := identity(old.Proxy)
		if err == nil {
			byIdentity[key] = old
		}
	}
	now := time.Now()
	for _, node := range nodes {
		key, err := identity(node.Proxy)
		old := byIdentity[key]
		if err == nil && old != nil {
			node.ID = old.ID
			node.Check = old.Check
			node.CreatedAt = old.CreatedAt
			node.UpdatedAt = now
			delete(byIdentity, key)
			continue
		}
		node.ID = alloc()
		node.CreatedAt = now
		node.UpdatedAt = now
	}
}

func (a *application) canAccessSubscription(user *User, sub *Subscription) bool {
	if user == nil || sub == nil {
		return false
	}
	return user.Role == "admin" || sub.OwnerID == user.ID
}

func (a *application) baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func subscriptionView(sub *Subscription, base string, withNodes bool) map[string]any {
	nodes := make([]map[string]any, 0, len(sub.Nodes))
	available := 0
	var totalLatency int64
	measured := 0
	for _, node := range sub.Nodes {
		view := map[string]any{
			"id":        node.ID,
			"name":      node.Name,
			"protocol":  node.Protocol,
			"server":    node.Server,
			"port":      node.Port,
			"transport": node.Transport,
			"check":     node.Check,
		}
		if !withNodes {
			continue
		}
		if node.Check != nil {
			if node.Check.Status == "ok" || node.Check.Status == "proxy_ok" {
				available++
			}
			latency := node.Check.ProxyMs
			if latency == 0 {
				latency = node.Check.TCPMs
			}
			if latency > 0 {
				totalLatency += latency
				measured++
			}
		}
		nodes = append(nodes, view)
	}
	average := int64(0)
	if measured > 0 {
		average = totalLatency / int64(measured)
	}
	return map[string]any{
		"id":             sub.ID,
		"name":           sub.Name,
		"ownerId":        sub.OwnerID,
		"enabled":        sub.Enabled,
		"nodeCount":      len(sub.Nodes),
		"availableCount": available,
		"averageLatency": average,
		"nodes":          nodes,
		"createdAt":      sub.CreatedAt,
		"updatedAt":      sub.UpdatedAt,
		"urls": map[string]string{
			"clash": base + "/sub/" + strconv.FormatInt(sub.ID, 10) + "/" + sub.Token + ".yaml",
			"v2ray": base + "/sub/" + strconv.FormatInt(sub.ID, 10) + "/" + sub.Token + ".txt",
		},
	}
}

func validSubscriptionName(name string) error {
	if len([]rune(name)) < 1 || len([]rune(name)) > 48 {
		return errors.New("订阅名称长度需为 1–48 个字符")
	}
	if strings.ContainsAny(name, "\r\n\t") {
		return errors.New("订阅名称不能包含换行或制表符")
	}
	return nil
}

func (a *application) registerSubscriptionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		user := userFrom(r)
		subs := a.store.ListSubscriptions(user.ID, user.Role == "admin")
		base := a.baseURL(r)
		views := make([]map[string]any, 0, len(subs))
		for _, sub := range subs {
			views = append(views, subscriptionView(sub, base, false))
		}
		writeJSON(w, http.StatusOK, map[string]any{"subscriptions": views})
	})

	mux.HandleFunc("POST /api/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		user := userFrom(r)
		var request struct {
			Name     string `json:"name"`
			Template string `json:"template"`
		}
		if !decodeJSON(w, r, &request) {
			return
		}
		name := strings.TrimSpace(request.Name)
		if err := validSubscriptionName(name); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		template := request.Template
		if strings.TrimSpace(template) == "" {
			if raw, err := os.ReadFile(a.templatePath); err == nil {
				template = string(raw)
			}
		}
		cleaned, err := cleanTemplate(template)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		token, err := newSecret(24)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法生成订阅令牌"})
			return
		}
		sub, err := a.store.CreateSubscription(user.ID, name, token, cleaned)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		a.store.Audit(user.ID, user.Username, "subscription_created", name, requestIP(r))
		writeJSON(w, http.StatusCreated, map[string]any{"subscription": subscriptionView(sub, a.baseURL(r), false)})
	})

	mux.HandleFunc("GET /api/subscriptions/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "订阅 ID 无效"})
			return
		}
		sub := a.store.GetSubscription(id)
		if sub == nil || !a.canAccessSubscription(userFrom(r), sub) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "订阅不存在"})
			return
		}
		view := subscriptionView(sub, a.baseURL(r), true)
		view["template"] = sub.Template
		writeJSON(w, http.StatusOK, map[string]any{"subscription": view})
	})

	mux.HandleFunc("PATCH /api/subscriptions/{id}", func(w http.ResponseWriter, r *http.Request) {
		user := userFrom(r)
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "订阅 ID 无效"})
			return
		}
		var request struct {
			Name    *string `json:"name"`
			Enabled *bool   `json:"enabled"`
		}
		if !decodeJSON(w, r, &request) {
			return
		}
		sub := a.store.GetSubscription(id)
		if sub == nil || !a.canAccessSubscription(user, sub) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "订阅不存在"})
			return
		}
		if request.Name != nil {
			name := strings.TrimSpace(*request.Name)
			if err := validSubscriptionName(name); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			for _, other := range a.store.ListSubscriptions(sub.OwnerID, false) {
				if other.ID != sub.ID && strings.EqualFold(other.Name, name) {
					writeJSON(w, http.StatusConflict, map[string]any{"error": "订阅名称已存在"})
					return
				}
			}
		}
		updated, err := a.store.UpdateSubscription(id, func(next *Subscription, _ func() int64) error {
			if request.Name != nil {
				next.Name = strings.TrimSpace(*request.Name)
			}
			if request.Enabled != nil {
				next.Enabled = *request.Enabled
			}
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		a.store.Audit(user.ID, user.Username, "subscription_updated", updated.Name, requestIP(r))
		writeJSON(w, http.StatusOK, map[string]any{"subscription": subscriptionView(updated, a.baseURL(r), false)})
	})

	mux.HandleFunc("DELETE /api/subscriptions/{id}", func(w http.ResponseWriter, r *http.Request) {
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
		if err := a.store.DeleteSubscription(id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		a.store.Audit(user.ID, user.Username, "subscription_deleted", sub.Name, requestIP(r))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/subscriptions/{id}/token", func(w http.ResponseWriter, r *http.Request) {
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
		token, err := newSecret(24)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法生成订阅令牌"})
			return
		}
		updated, err := a.store.UpdateSubscription(id, func(next *Subscription, _ func() int64) error {
			next.Token = token
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		a.store.Audit(user.ID, user.Username, "subscription_token_reset", sub.Name, requestIP(r))
		writeJSON(w, http.StatusOK, map[string]any{"subscription": subscriptionView(updated, a.baseURL(r), true)})
	})

	mux.HandleFunc("GET /api/subscriptions/{id}/yaml", func(w http.ResponseWriter, r *http.Request) {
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
		rendered, err := renderSubscription(sub)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"yaml": rendered})
	})

	mux.HandleFunc("POST /api/subscriptions/{id}/nodes", func(w http.ResponseWriter, r *http.Request) {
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
		var request struct {
			Links     string         `json:"links"`
			NodesYAML string         `json:"nodesYaml"`
			Servers   string         `json:"servers"`
			Options   ConvertOptions `json:"options"`
		}
		if !decodeJSON(w, r, &request) {
			return
		}
		if strings.TrimSpace(request.Links) == "" && strings.TrimSpace(request.NodesYAML) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请粘贴分享链接或节点 YAML"})
			return
		}
		rendered, err := renderSubscription(sub)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		result, err := Convert(ctx, ConvertRequest{
			Template:  rendered,
			Links:     request.Links,
			NodesYAML: request.NodesYAML,
			Servers:   request.Servers,
			Options: ConvertOptions{
				CleanExisting: false,
				SyncGroups:    true,
				Country:       request.Options.Country,
			},
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		nodes, err := parseNodes(result.YAML)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "解析转换结果失败：" + err.Error()})
			return
		}
		updated, err := a.store.UpdateSubscription(id, func(next *Subscription, alloc func() int64) error {
			mergeNodeState(nodes, next.Nodes, alloc)
			next.Nodes = nodes
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "保存节点失败：" + err.Error()})
			return
		}
		a.store.Audit(user.ID, user.Username, "nodes_added", fmt.Sprintf("%s +%d", sub.Name, result.Added), requestIP(r))
		writeJSON(w, http.StatusOK, map[string]any{
			"added":        result.Added,
			"skipped":      result.Skipped,
			"unsupported":  result.Unsupported,
			"total":        len(nodes),
			"warnings":     result.Warnings,
			"subscription": subscriptionView(updated, a.baseURL(r), true),
		})
	})

	mux.HandleFunc("DELETE /api/subscriptions/{id}/nodes/{nodeId}", func(w http.ResponseWriter, r *http.Request) {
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
		index := -1
		for i, node := range sub.Nodes {
			if node.ID == nodeID {
				index = i
				break
			}
		}
		if index < 0 {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "节点不存在"})
			return
		}
		rendered, err := renderSubscription(sub)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		result, err := deleteYAML(rendered, &index)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		deletedName := sub.Nodes[index].Name
		nodes, err := parseNodes(result.YAML)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "解析删除结果失败：" + err.Error()})
			return
		}
		template, err := templateFromRendered(result.YAML)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "更新订阅模板失败：" + err.Error()})
			return
		}
		updated, err := a.store.UpdateSubscription(id, func(next *Subscription, alloc func() int64) error {
			mergeNodeState(nodes, next.Nodes, alloc)
			next.Nodes = nodes
			next.Template = template
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "保存节点失败：" + err.Error()})
			return
		}
		a.store.Audit(user.ID, user.Username, "node_deleted", sub.Name+" / "+deletedName, requestIP(r))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removedRules": result.RemovedRules, "subscription": subscriptionView(updated, a.baseURL(r), true)})
	})

	mux.HandleFunc("PATCH /api/subscriptions/{id}/nodes/{nodeId}", func(w http.ResponseWriter, r *http.Request) {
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
		var request struct {
			Name string `json:"name"`
		}
		if !decodeJSON(w, r, &request) {
			return
		}
		index := -1
		names := make([]string, len(sub.Nodes))
		for i, node := range sub.Nodes {
			names[i] = node.Name
			if node.ID == nodeID {
				index = i
			}
		}
		if index < 0 {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "节点不存在"})
			return
		}
		names[index] = request.Name
		rendered, err := renderSubscription(sub)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		renamed, err := renameYAML(rendered, names)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		nodes, err := parseNodes(renamed)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "解析重命名结果失败：" + err.Error()})
			return
		}
		template, err := templateFromRendered(renamed)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "更新订阅模板失败：" + err.Error()})
			return
		}
		updated, err := a.store.UpdateSubscription(id, func(next *Subscription, alloc func() int64) error {
			mergeNodeState(nodes, next.Nodes, alloc)
			next.Nodes = nodes
			next.Template = template
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "保存节点失败：" + err.Error()})
			return
		}
		a.store.Audit(user.ID, user.Username, "node_renamed", sub.Name+" / "+request.Name, requestIP(r))
		writeJSON(w, http.StatusOK, map[string]any{"subscription": subscriptionView(updated, a.baseURL(r), true)})
	})
}

// publicSubscription resolves a tokenized, signed-out subscription URL.
func (a *application) publicSubscription(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	sub := a.store.GetSubscription(id)
	if sub == nil || !sub.Enabled {
		http.NotFound(w, r)
		return
	}
	file := r.PathValue("file")
	extension := ""
	switch {
	case strings.HasSuffix(file, ".yaml"):
		extension = ".yaml"
	case strings.HasSuffix(file, ".txt"):
		extension = ".txt"
	default:
		http.NotFound(w, r)
		return
	}
	provided := strings.TrimSuffix(file, extension)
	if subtle.ConstantTimeCompare([]byte(provided), []byte(sub.Token)) != 1 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if extension == ".yaml" {
		rendered, err := renderSubscription(sub)
		if err != nil {
			http.Error(w, "订阅生成失败", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
		w.Header().Set("Content-Disposition", "inline; filename="+sanitizeFilename(sub.Name)+".yaml")
		_, _ = w.Write([]byte(rendered))
		return
	}
	links := make([]string, 0, len(sub.Nodes))
	for _, node := range sub.Nodes {
		link, err := v2rayProxyLink(node.Proxy)
		if err != nil {
			continue
		}
		links = append(links, link)
	}
	body := base64.StdEncoding.EncodeToString([]byte(strings.Join(links, "\n")))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", "inline; filename="+sanitizeFilename(sub.Name)+".txt")
	_, _ = w.Write([]byte(body))
}

func sanitizeFilename(name string) string {
	replacer := strings.NewReplacer("/", "_", "\\", "_", "\"", "_", ":", "_", "\n", "_", "\r", "_")
	out := strings.TrimSpace(replacer.Replace(name))
	if out == "" {
		return "subscription"
	}
	return out
}
