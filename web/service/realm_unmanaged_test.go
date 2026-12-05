package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"x-ui/database"
	"x-ui/database/model"
)

// 未托管规则可编辑/可删除：收编、删除、合并写配置三条新路径的回归测试。
// 重点：面板一次写配置不得清空现配置里的未托管端点（bwg 4 条全是未托管）；
// 收编改监听后旧端点不得残留；删除未托管只删那一条。

// realmTestConfigPath 测试用的现配置文件路径（loadActiveRealmConfig 在
// 开发机上退回 <包目录>/bin/realm.json）。
func realmTestConfigPath(t *testing.T) string {
	t.Helper()
	p := filepath.Join("bin", "realm.json")
	t.Cleanup(func() { os.RemoveAll("bin") })
	return p
}

func realmTestWriteConfig(t *testing.T, eps []realmEndpoint) {
	t.Helper()
	cfg := realmConfigFile{}
	cfg.Network.NoTCP = false
	cfg.Network.UseUDP = true
	cfg.Endpoints = eps
	bs, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if err := os.MkdirAll("bin", 0755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	if err := os.WriteFile(realmTestConfigPath(t), bs, 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func realmTestReadConfig(t *testing.T) realmConfigFile {
	t.Helper()
	bs, err := os.ReadFile(realmTestConfigPath(t))
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	var cfg realmConfigFile
	if err := json.Unmarshal(bs, &cfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	return cfg
}

func realmTestSetupDB(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "realm_test.db")
	if err := database.InitDB(path); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { database.CloseDB() })
}

func realmTestEndpoint(listen, remote, nodeLink string) realmEndpoint {
	return realmEndpoint{Listen: listen, Remote: remote, NodeLink: nodeLink}
}

func realmTestRule(listenIP string, listenPort int, remoteHost string, remotePort int, nodeLink string) *model.RealmRule {
	return &model.RealmRule{
		ListenIP: listenIP, ListenPort: listenPort,
		RemoteHost: remoteHost, RemotePort: remotePort,
		Protocol: "both", Transport: "plain", NodeLink: nodeLink, Enable: true,
	}
}

func TestMergeExistingEndpoints(t *testing.T) {
	cfg := &realmConfigFile{}
	enabled := realmTestRule("0.0.0.0", 18001, "1.2.3.4", 443, "vless://u1@1.2.3.4:443")
	disabled := realmTestRule("0.0.0.0", 18002, "5.6.7.8", 443, "")
	disabled.Enable = false
	cfg.Endpoints = append(cfg.Endpoints, realmEndpoint{
		Listen: "0.0.0.0:18001", Remote: "1.2.3.4:443", NodeLink: "vless://u1@1.2.3.4:443",
	})
	existing := []realmEndpoint{
		realmTestEndpoint("0.0.0.0:18001", "1.2.3.4:443", "vless://u1@1.2.3.4:443"), // 与库规则重复，跳过
		realmTestEndpoint("[::]:18003", "9.9.9.9:8443", "vless://u3@9.9.9.9:8443"),  // 未托管，保留
		realmTestEndpoint("0.0.0.0:18002", "5.6.7.8:443", ""),                       // 对应已禁用库规则，跳过
		realmTestEndpoint("0.0.0.0:18001", "8.8.8.8:53", ""),                        // 监听端口与库规则冲突，跳过
	}
	mergeExistingEndpoints(cfg, []*model.RealmRule{enabled, disabled}, existing)
	if len(cfg.Endpoints) != 2 {
		t.Fatalf("merged endpoints = %d, want 2: %+v", len(cfg.Endpoints), cfg.Endpoints)
	}
	found := false
	for _, ep := range cfg.Endpoints {
		if ep.Listen == "[::]:18003" && ep.NodeLink == "vless://u3@9.9.9.9:8443" {
			found = true
		}
	}
	if !found {
		t.Fatalf("unmanaged endpoint [::]:18003 with node_link not preserved: %+v", cfg.Endpoints)
	}
}

func TestDropRealmEndpointByListen(t *testing.T) {
	eps := []realmEndpoint{
		realmTestEndpoint("0.0.0.0:18010", "10.0.0.1:8080", ""),
		realmTestEndpoint("[::]:18011", "10.0.0.2:8080", ""),
		realmTestEndpoint("0.0.0.0:18012", "10.0.0.3:8080", ""),
	}
	out := dropRealmEndpointByListen(eps, "[::]:18011")
	if len(out) != 2 {
		t.Fatalf("after drop = %d, want 2", len(out))
	}
	for _, ep := range out {
		if strings.Contains(ep.Listen, "18011") {
			t.Fatalf("18011 not dropped: %+v", out)
		}
	}
}

func TestAdoptUnmanagedRule(t *testing.T) {
	realmTestSetupDB(t)
	realmTestWriteConfig(t, []realmEndpoint{
		realmTestEndpoint("0.0.0.0:18010", "10.0.0.1:8080", "vless://uA@10.0.0.1:8080"),
		realmTestEndpoint("[::]:18011", "10.0.0.2:8080", ""),
	})
	s := &RealmService{}
	// 收编 18010，监听改成 18099，node_link 一并带过去
	rule := realmTestRule("0.0.0.0", 18099, "10.0.0.1", 8080, "vless://uA@10.0.0.1:8080")
	rule.Remark = "adopted"
	if err := s.AdoptRule("0.0.0.0:18010", rule); err != nil {
		t.Fatalf("AdoptRule: %v", err)
	}
	if rule.ID == 0 {
		t.Fatalf("adopted rule has no ID")
	}
	db := database.GetDB()
	var count int64
	if err := db.Model(model.RealmRule{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("db rules = %d, want 1 (err %v)", count, err)
	}
	var row model.RealmRule
	if err := db.First(&row).Error; err != nil {
		t.Fatalf("read adopted row: %v", err)
	}
	if row.ListenPort != 18099 || row.NodeLink != "vless://uA@10.0.0.1:8080" {
		t.Fatalf("adopted row wrong: %+v", row)
	}
	cfg := realmTestReadConfig(t)
	if len(cfg.Endpoints) != 2 {
		t.Fatalf("config endpoints = %d, want 2: %+v", len(cfg.Endpoints), cfg.Endpoints)
	}
	seen := map[string]bool{}
	for _, ep := range cfg.Endpoints {
		seen[ep.Listen] = true
		if ep.Listen == "0.0.0.0:18099" && ep.NodeLink != "vless://uA@10.0.0.1:8080" {
			t.Fatalf("adopted endpoint lost node_link: %+v", ep)
		}
	}
	if seen["0.0.0.0:18010"] {
		t.Fatalf("old endpoint 18010 still present after adopt: %+v", cfg.Endpoints)
	}
	if !seen["[::]:18011"] {
		t.Fatalf("other unmanaged endpoint 18011 lost after adopt: %+v", cfg.Endpoints)
	}
}

func TestDeleteUnmanagedRule(t *testing.T) {
	realmTestSetupDB(t)
	realmTestWriteConfig(t, []realmEndpoint{
		realmTestEndpoint("0.0.0.0:18010", "10.0.0.1:8080", "vless://uA@10.0.0.1:8080"),
		realmTestEndpoint("[::]:18011", "10.0.0.2:8080", ""),
	})
	s := &RealmService{}
	if err := s.DeleteUnmanagedRule("[::]:18011"); err != nil {
		t.Fatalf("DeleteUnmanagedRule: %v", err)
	}
	cfg := realmTestReadConfig(t)
	if len(cfg.Endpoints) != 1 || cfg.Endpoints[0].Listen != "0.0.0.0:18010" {
		t.Fatalf("config after delete = %+v, want only 18010", cfg.Endpoints)
	}
	if cfg.Endpoints[0].NodeLink != "vless://uA@10.0.0.1:8080" {
		t.Fatalf("remaining endpoint lost node_link: %+v", cfg.Endpoints[0])
	}
	if err := s.DeleteUnmanagedRule("[::]:18011"); err == nil {
		t.Fatalf("deleting a nonexistent rule should fail")
	}
}

func TestWriteRealmConfigPreservesUnmanaged(t *testing.T) {
	realmTestSetupDB(t)
	realmTestWriteConfig(t, []realmEndpoint{
		realmTestEndpoint("0.0.0.0:18010", "10.0.0.1:8080", "vless://uA@10.0.0.1:8080"),
		realmTestEndpoint("[::]:18011", "10.0.0.2:8080", ""),
	})
	s := &RealmService{}
	// 面板新增一条托管规则：写配置时未托管的两条必须原样保留
	rule := realmTestRule("0.0.0.0", 18012, "10.0.0.3", 80, "")
	rule.Remark = "managed-new"
	if err := s.AddRule(rule); err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	cfg := realmTestReadConfig(t)
	if len(cfg.Endpoints) != 3 {
		t.Fatalf("config endpoints = %d, want 3 (managed + 2 unmanaged): %+v", len(cfg.Endpoints), cfg.Endpoints)
	}
	links := map[string]string{}
	for _, ep := range cfg.Endpoints {
		links[ep.Listen] = ep.NodeLink
	}
	if links["0.0.0.0:18010"] != "vless://uA@10.0.0.1:8080" {
		t.Fatalf("unmanaged node_link lost on managed add: %+v", cfg.Endpoints)
	}
}
