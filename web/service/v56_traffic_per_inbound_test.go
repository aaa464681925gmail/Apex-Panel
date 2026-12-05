package service

import (
	"fmt"
	"os"
	"testing"

	"x-ui/database"
	"x-ui/database/model"
	"x-ui/xray"
)

// v56-perinbound: 入站流量必须等于其名下客户端流量之和。
// 场景：同一 email 挂在多个入站上（订阅器10 在 1/10/16/17），
// 面板以前把该 email 的全量（所有入站之和）显示在单个入站下，
// 导致客户端 2.41GB > 入站 753MB。本测试用临时库验证修复。

const v56Shared = "非优化线路订阅器10"

func v56Settings(emails ...string) string {
	s := `{"clients":[`
	for i, e := range emails {
		if i > 0 {
			s += ","
		}
		s += fmt.Sprintf(`{"id":"uuid-%s","email":%q,"totalGB":0,"expiryTime":0,"reset":0,"enable":true}`, e, e)
	}
	return s + `]}`
}

func v56SetupDB(t *testing.T, path string) *InboundService {
	t.Helper()
	os.Remove(path)
	if err := database.InitDB(path); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() {
		database.CloseDB()
		os.Remove(path)
	})
	db := database.GetDB()
	s := &InboundService{}
	// 4 个入站共享同一客户端（skyline 实况：1 SSR、10 CDN、16/17 REALITY）。
	inbounds := []model.Inbound{
		{Id: 1, UserId: 1, Tag: "inbound-1", Protocol: "shadowsocks", Settings: v56Settings(v56Shared)},
		{Id: 10, UserId: 1, Tag: "inbound-10", Protocol: "vless", Settings: v56Settings(v56Shared)},
		{Id: 16, UserId: 1, Tag: "inbound-10447", Protocol: "vless", Settings: v56Settings(v56Shared, "非优化线路订阅器8", "非优化线路订阅器9")},
		{Id: 17, UserId: 1, Tag: "inbound-10448", Protocol: "vless", Settings: v56Settings(v56Shared)},
	}
	for i := range inbounds {
		if err := db.Create(&inbounds[i]).Error; err != nil {
			t.Fatalf("create inbound %d: %v", inbounds[i].Id, err)
		}
	}
	return s
}

// 取某入站的 up/down 与名下客户端行之和。
func v56ReadInbound(t *testing.T, id int) (up, down, sumUp, sumDown int64) {
	t.Helper()
	db := database.GetDB()
	var in model.Inbound
	if err := db.First(&in, id).Error; err != nil {
		t.Fatalf("read inbound %d: %v", id, err)
	}
	var rows []xray.ClientTraffic
	if err := db.Where("inbound_id = ?", id).Find(&rows).Error; err != nil {
		t.Fatalf("read client rows %d: %v", id, err)
	}
	for _, r := range rows {
		sumUp += r.Up
		sumDown += r.Down
	}
	return in.Up, in.Down, sumUp, sumDown
}

func v56ReadRow(t *testing.T, inboundId int, email string) *xray.ClientTraffic {
	t.Helper()
	db := database.GetDB()
	var r xray.ClientTraffic
	if err := db.Where("inbound_id = ? AND email = ?", inboundId, email).First(&r).Error; err != nil {
		t.Fatalf("read row %d/%s: %v", inboundId, email, err)
	}
	return &r
}

// TestV56ResolveTrafficInbound 归属纯函数：单入站直接归属；多入站优先
// access log last-seen；再回退到现有行入站；无可靠信号时返回 0（不归属，
// v58 bug 7：删掉“取最小 id”的猜测回退）。
func TestV56ResolveTrafficInbound(t *testing.T) {
	tagToInbound := map[string]int{"inbound-10447": 16, "inbound-10": 10, "inbound-1": 1}
	// 单入站。
	if got := resolveTrafficInbound([]int{16}, tagToInbound, "", 0); got != 16 {
		t.Fatalf("single: got %d, want 16", got)
	}
	// 多入站 + last-seen 命中。
	if got := resolveTrafficInbound([]int{1, 10, 16, 17}, tagToInbound, "inbound-10447", 10); got != 16 {
		t.Fatalf("last-seen: got %d, want 16", got)
	}
	// last-seen 不在候选中，回退到现有行入站。
	if got := resolveTrafficInbound([]int{1, 10, 16, 17}, tagToInbound, "inbound-99999", 10); got != 10 {
		t.Fatalf("existing fallback: got %d, want 10", got)
	}
	// 无 last-seen、无现有行，不归属（v58 bug 7：不再取最小 id 猜）。
	if got := resolveTrafficInbound([]int{1, 10, 16, 17}, tagToInbound, "", 0); got != 0 {
		t.Fatalf("no signal: got %d, want 0 (unattributed)", got)
	}
	// 无候选。
	if got := resolveTrafficInbound(nil, tagToInbound, "inbound-10447", 0); got != 0 {
		t.Fatalf("no candidate: got %d, want 0", got)
	}
}

// TestV56Attributor access log 增量解析：tag/email 同行，截断后从头重读。
func TestV56Attributor(t *testing.T) {
	path := "/tmp/v56-access.log"
	os.Remove(path)
	log1 := "2026/11/30 19:18:31 from 127.0.0.1:7950 accepted udp:x:4040 [inbound-10447 -> blocked] email: " + v56Shared + "\n" +
		"2026/11/30 19:18:32 from 127.0.0.1:55804 accepted tcp:127.0.0.1:62789 [api -> api]\n"
	if err := os.WriteFile(path, []byte(log1), 0o644); err != nil {
		t.Fatal(err)
	}
	SetTrafficAttributionLogPath(path)
	defer ResetTrafficAttribution()
	RefreshTrafficAttribution()
	if got := LastSeenInboundTag(v56Shared); got != "inbound-10447" {
		t.Fatalf("last-seen: got %q, want inbound-10447", got)
	}
	// 追加一行到入站 10，last-seen 应更新。
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(f, "2026/11/30 19:18:40 from 127.0.0.1:7951 accepted tcp:x:443 [inbound-10 -> direct] email: %s\n", v56Shared)
	f.Close()
	RefreshTrafficAttribution()
	if got := LastSeenInboundTag(v56Shared); got != "inbound-10" {
		t.Fatalf("last-seen after append: got %q, want inbound-10", got)
	}
	// 截断日志（模拟 CheckDeviceLimitJob 清空），应从头重读且不丢新行。
	if err := os.WriteFile(path, []byte("2026/11/30 19:19:00 from 127.0.0.1:7952 accepted tcp:x:443 [inbound-10448 -> direct] email: "+v56Shared+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	RefreshTrafficAttribution()
	if got := LastSeenInboundTag(v56Shared); got != "inbound-10448" {
		t.Fatalf("last-seen after truncate: got %q, want inbound-10448", got)
	}
}

// TestV56PerInboundTrafficSync 端到端：10 秒增量按归属记行，
// 入站 == 名下客户端之和；共享客户端的总量不变；其他入站不受影响。
func TestV56PerInboundTrafficSync(t *testing.T) {
	s := v56SetupDB(t, "/tmp/v56test.db")
	db := database.GetDB()

	// access log：共享客户端走入站 16（REALITY 10447）。
	logPath := "/tmp/v56-access2.log"
	os.Remove(logPath)
	if err := os.WriteFile(logPath, []byte("2026/11/30 19:18:31 from 1.2.3.4:1234 accepted tcp:x:443 [inbound-10447 -> direct] email: "+v56Shared+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	SetTrafficAttributionLogPath(logPath)
	defer ResetTrafficAttribution()
	RefreshTrafficAttribution()

	mb := int64(1024 * 1024)
	// 第一轮：共享客户端在入站 16 上产生 500MB 下行 + 100MB 上行；
	// 订阅器8 在入站 16 上 200MB 下行；订阅器9 不动。
	inTraffics := []*xray.Traffic{
		{Tag: "inbound-10447", IsInbound: true, Up: 100 * mb, Down: 700 * mb},
	}
	clientTraffics := []*xray.ClientTraffic{
		{Email: v56Shared, Up: 100 * mb, Down: 500 * mb},
		{Email: "非优化线路订阅器8", Up: 0, Down: 200 * mb},
	}
	if err, _ := s.AddTraffic(inTraffics, clientTraffics); err != nil {
		t.Fatalf("AddTraffic: %v", err)
	}
	// 入站 16 必须等于名下客户端之和（600MB 上行 100 + 下行 700）。
	up, down, sumUp, sumDown := v56ReadInbound(t, 16)
	if up != sumUp || down != sumDown {
		t.Fatalf("inbound 16: up/down=%d/%d, clients sum=%d/%d, want equal", up, down, sumUp, sumDown)
	}
	if up != 100*mb || down != 700*mb {
		t.Fatalf("inbound 16: got %d/%d, want %d/%d", up, down, 100*mb, 700*mb)
	}
	// 共享客户端在入站 16 的行是 100/500；其他入站的行是 0（或不存在）。
	r16 := v56ReadRow(t, 16, v56Shared)
	if r16.Up != 100*mb || r16.Down != 500*mb {
		t.Fatalf("row 16/shared: got %d/%d, want %d/%d", r16.Up, r16.Down, 100*mb, 500*mb)
	}
	for _, id := range []int{1, 10, 17} {
		var r xray.ClientTraffic
		if err := db.Where("inbound_id = ? AND email = ?", id, v56Shared).First(&r).Error; err == nil {
			if r.Up != 0 || r.Down != 0 {
				t.Fatalf("row %d/shared: got %d/%d, want 0/0", id, r.Up, r.Down)
			}
		}
		up, down, sumUp, sumDown := v56ReadInbound(t, id)
		if up != 0 || down != 0 || sumUp != 0 || sumDown != 0 {
			t.Fatalf("inbound %d: got %d/%d sum %d/%d, want all 0", id, up, down, sumUp, sumDown)
		}
	}
	// 客户端总量（聚合）仍是 600MB。
	agg, err := s.GetClientTrafficByEmail(v56Shared)
	if err != nil || agg == nil {
		t.Fatalf("aggregate: %v %v", agg, err)
	}
	if agg.Up+agg.Down != 600*mb {
		t.Fatalf("aggregate total: got %d, want %d", agg.Up+agg.Down, 600*mb)
	}

	// 第二轮：共享客户端改走入站 10（CDN），再产生 50MB 上行 + 50MB 下行。
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(f, "2026/11/30 19:19:31 from 1.2.3.4:1234 accepted tcp:x:443 [inbound-10 -> direct] email: %s\n", v56Shared)
	f.Close()
	RefreshTrafficAttribution()
	inTraffics2 := []*xray.Traffic{{Tag: "inbound-10", IsInbound: true, Up: 50 * mb, Down: 50 * mb}}
	clientTraffics2 := []*xray.ClientTraffic{{Email: v56Shared, Up: 50 * mb, Down: 50 * mb}}
	if err, _ := s.AddTraffic(inTraffics2, clientTraffics2); err != nil {
		t.Fatalf("AddTraffic round 2: %v", err)
	}
	// 入站 10 现在是 50/50，且等于其客户端之和；入站 16 保持 100/700 不变。
	up, down, sumUp, sumDown = v56ReadInbound(t, 10)
	if up != 50*mb || down != 50*mb || up != sumUp || down != sumDown {
		t.Fatalf("inbound 10: got %d/%d sum %d/%d, want 50/50", up, down, sumUp, sumDown)
	}
	up, down, sumUp, sumDown = v56ReadInbound(t, 16)
	if up != 100*mb || down != 700*mb || up != sumUp || down != sumDown {
		t.Fatalf("inbound 16 after round 2: got %d/%d sum %d/%d, want 100/700", up, down, sumUp, sumDown)
	}
	// 客户端总量累计 700MB。
	agg, _ = s.GetClientTrafficByEmail(v56Shared)
	if agg.Up+agg.Down != 700*mb {
		t.Fatalf("aggregate after round 2: got %d, want %d", agg.Up+agg.Down, 700*mb)
	}
}

// TestV56ResetPerInbound v39 语义在按入站分行后仍成立：单客户端重置只
// 扣减所属入站；入站重置只清零名下客户端；其他入站不受影响。
func TestV56ResetPerInbound(t *testing.T) {
	s := v56SetupDB(t, "/tmp/v56test-reset.db")
	db := database.GetDB()
	gb := int64(1024 * 1024 * 1024)
	// 预置流量：共享客户端在 16 上 1GB、在 10 上 2GB；订阅器8 在 16 上 1GB；
	// 入站 16 总量 2GB、入站 10 总量 2GB（与客户端之和一致）。
	seed := func() {
		db.Exec("DELETE FROM client_traffics")
		db.Exec("UPDATE inbounds SET up=0, down=0")
		for _, r := range []xray.ClientTraffic{
			{InboundId: 16, Email: v56Shared, Enable: true, Up: gb / 2, Down: gb / 2},
			{InboundId: 10, Email: v56Shared, Enable: true, Up: gb, Down: gb},
			{InboundId: 16, Email: "非优化线路订阅器8", Enable: true, Up: gb / 2, Down: gb / 2},
		} {
			if err := db.Create(&r).Error; err != nil {
				t.Fatalf("seed row: %v", err)
			}
		}
		db.Model(&model.Inbound{}).Where("id = ?", 16).Updates(map[string]any{"up": gb, "down": gb})
		db.Model(&model.Inbound{}).Where("id = ?", 10).Updates(map[string]any{"up": gb, "down": gb})
	}
	// 单客户端重置（入站 16 下的共享客户端）：只扣入站 16，入站 10 不动。
	seed()
	if _, err := s.ResetClientTraffic(16, v56Shared); err != nil {
		t.Fatalf("reset client 16: %v", err)
	}
	if up, down, sumUp, sumDown := v56ReadInbound(t, 16); up != gb/2 || down != gb/2 || up != sumUp || down != sumDown {
		t.Fatalf("inbound 16 after client reset: %d/%d sum %d/%d, want 0.5/0.5", up, down, sumUp, sumDown)
	}
	if up, down, _, _ := v56ReadInbound(t, 10); up != gb || down != gb {
		t.Fatalf("inbound 10 changed: %d/%d, want %d/%d", up, down, gb, gb)
	}
	if r := v56ReadRow(t, 10, v56Shared); r.Up != gb || r.Down != gb {
		t.Fatalf("row 10/shared changed: %d/%d", r.Up, r.Down)
	}
	// 入站重置（16）：入站 16 与其名下客户端全清零，入站 10 不动。
	seed()
	if err := s.ResetSingleInboundTraffic(16); err != nil {
		t.Fatalf("reset inbound 16: %v", err)
	}
	if up, down, sumUp, sumDown := v56ReadInbound(t, 16); up != 0 || down != 0 || sumUp != 0 || sumDown != 0 {
		t.Fatalf("inbound 16 after reset: %d/%d sum %d/%d, want 0", up, down, sumUp, sumDown)
	}
	if up, down, _, _ := v56ReadInbound(t, 10); up != gb || down != gb {
		t.Fatalf("inbound 10 changed after inbound 16 reset: %d/%d", up, down)
	}
	// 按 email 重置：所有入站的行都清零，各入站同步扣减。
	seed()
	if err := s.ResetClientTrafficByEmail(v56Shared); err != nil {
		t.Fatalf("reset by email: %v", err)
	}
	if up, down, sumUp, sumDown := v56ReadInbound(t, 16); up != gb/2 || down != gb/2 || up != sumUp || down != sumDown {
		t.Fatalf("inbound 16 after email reset: %d/%d sum %d/%d, want 0.5/0.5", up, down, sumUp, sumDown)
	}
	if up, down, sumUp, sumDown := v56ReadInbound(t, 10); up != 0 || down != 0 || sumUp != 0 || sumDown != 0 {
		t.Fatalf("inbound 10 after email reset: %d/%d sum %d/%d, want 0", up, down, sumUp, sumDown)
	}
	if r := v56ReadRow(t, 16, v56Shared); r.Up != 0 || r.Down != 0 {
		t.Fatalf("row 16/shared after email reset: %d/%d", r.Up, r.Down)
	}
}

// TestV56MigrationSplit 旧库（email 单列唯一、一个 email 一行）迁移后：
// 同一 email 在多个入站各有一行，总量不变，旧唯一索引已删，
// (inbound_id, email) 复合唯一索引生效。
func TestV56MigrationSplit(t *testing.T) {
	s := v56SetupDB(t, "/tmp/v56test-mig.db")
	db := database.GetDB()
	// 模拟旧库：删复合索引，建 email 单列唯一索引，只留一行（在入站 16）。
	db.Exec(`DROP INDEX IF EXISTS idx_ct_inbound_email`)
	db.Exec(`CREATE UNIQUE INDEX idx_client_traffics_email ON client_traffics(email)`)
	db.Exec("DELETE FROM client_traffics")
	gb := int64(1024 * 1024 * 1024)
	if err := db.Create(&xray.ClientTraffic{InboundId: 16, Email: v56Shared, Enable: true, Up: gb / 2, Down: gb / 2, AllTime: gb, Total: 0}).Error; err != nil {
		t.Fatalf("seed old row: %v", err)
	}
	s.MigrationSplitClientTrafficsByInbound()
	// 旧索引已删。
	var n int64
	db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND tbl_name='client_traffics' AND name='idx_client_traffics_email'`).Scan(&n)
	if n != 0 {
		t.Fatalf("old email unique index still exists")
	}
	// 4 个入站各有一行；v58 回归修复：迁移不再清零当期计数——
	// 旧行（入站 16）保留原流量（up/down 各 0.5GB），新补的行从 0 起；
	// 终身 all_time 保留在 16 的行里（1GB）。
	var rows []xray.ClientTraffic
	if err := db.Where("email = ?", v56Shared).Find(&rows).Error; err != nil {
		t.Fatalf("read rows: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("rows for shared email: got %d, want 4", len(rows))
	}
	var total, allTime int64
	for _, r := range rows {
		total += r.Up + r.Down
		allTime += r.AllTime
		if r.InboundId == 16 {
			if r.Up != gb/2 || r.Down != gb/2 {
				t.Fatalf("row 16: got up/down=%d/%d, want %d/%d (live counters preserved)", r.Up, r.Down, gb/2, gb/2)
			}
		} else if r.Up != 0 || r.Down != 0 {
			t.Fatalf("row %d: got %d/%d, want 0/0 (new row)", r.InboundId, r.Up, r.Down)
		}
	}
	if total != gb {
		t.Fatalf("total up/down after migrate: got %d, want %d (preserved)", total, gb)
	}
	if allTime != gb {
		t.Fatalf("all_time preserved: got %d, want %d", allTime, gb)
	}
	// 入站当期不动（种子里入站 16 本就是 0/0，迁移不改它）。
	var in model.Inbound
	db.First(&in, 16)
	if in.Up != 0 || in.Down != 0 {
		t.Fatalf("inbound 16 after migrate: got %d/%d, want 0/0", in.Up, in.Down)
	}
	// 复合唯一索引生效：再插重复 (16, shared) 应失败。
	if err := db.Create(&xray.ClientTraffic{InboundId: 16, Email: v56Shared, Enable: true}).Error; err == nil {
		t.Fatalf("duplicate (inbound, email) insert should fail")
	}
	// 迁移幂等：再跑一次行数不变。
	s.MigrationSplitClientTrafficsByInbound()
	if err := db.Where("email = ?", v56Shared).Find(&rows).Error; err != nil {
		t.Fatalf("re-read rows: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("rows after re-migrate: got %d, want 4", len(rows))
	}
	// 孤儿行清理是按 (入站, 客户端) 的：删入站 17 设置里的客户端后，
	// 只删 17 的行，16 的行保留。
	db.Model(&model.Inbound{}).Where("id = ?", 17).Update("settings", `{"clients":[]}`)
	s.MigrationRemoveOrphanedTraffics()
	if err := db.Where("email = ?", v56Shared).Find(&rows).Error; err != nil {
		t.Fatalf("read rows after orphan cleanup: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows after orphan cleanup: got %d, want 3", len(rows))
	}
	for _, r := range rows {
		if r.InboundId == 17 {
			t.Fatalf("row 17 should have been removed")
		}
	}
}

// TestSuffixEmailPerInboundTrafficSync 方案3：xray 邮箱带入站后缀
// （email#入站 id）时，后缀本身就是归属——同一邮箱同时在两个入站
// 有流量，不靠 access log、不靠粘性，直接各记各的入站行，互不串。
// 行里存原邮箱（剥后缀），面板显示/订阅/guard 口径不变。
func TestSuffixEmailPerInboundTrafficSync(t *testing.T) {
	s := v56SetupDB(t, "/tmp/v56test-suffix.db")
	db := database.GetDB()
	mb := int64(1024 * 1024)

	// 共享客户端同时在入站 16（10447）与入站 10（CDN）产生流量，
	// xray 侧邮箱带后缀；全程不设 access log（无 last-seen 信号）。
	inTraffics := []*xray.Traffic{
		{Tag: "inbound-10447", IsInbound: true, Up: 100 * mb, Down: 500 * mb},
		{Tag: "inbound-10", IsInbound: true, Up: 50 * mb, Down: 50 * mb},
	}
	clientTraffics := []*xray.ClientTraffic{
		{Email: v56Shared + "#16", Up: 100 * mb, Down: 500 * mb},
		{Email: v56Shared + "#10", Up: 50 * mb, Down: 50 * mb},
	}
	if err, _ := s.AddTraffic(inTraffics, clientTraffics); err != nil {
		t.Fatalf("AddTraffic: %v", err)
	}
	// 入站 16 的行是原邮箱 100/500，入站 10 的行是原邮箱 50/50。
	r16 := v56ReadRow(t, 16, v56Shared)
	if r16.Up != 100*mb || r16.Down != 500*mb {
		t.Fatalf("row 16/shared: got %d/%d, want %d/%d", r16.Up, r16.Down, 100*mb, 500*mb)
	}
	r10 := v56ReadRow(t, 10, v56Shared)
	if r10.Up != 50*mb || r10.Down != 50*mb {
		t.Fatalf("row 10/shared: got %d/%d, want %d/%d", r10.Up, r10.Down, 50*mb, 50*mb)
	}
	// 入站 == 名下客户端之和；其他入站不受影响。
	up, down, sumUp, sumDown := v56ReadInbound(t, 16)
	if up != 100*mb || down != 500*mb || up != sumUp || down != sumDown {
		t.Fatalf("inbound 16: got %d/%d sum %d/%d, want 100/500", up, down, sumUp, sumDown)
	}
	up, down, sumUp, sumDown = v56ReadInbound(t, 10)
	if up != 50*mb || down != 50*mb || up != sumUp || down != sumDown {
		t.Fatalf("inbound 10: got %d/%d sum %d/%d, want 50/50", up, down, sumUp, sumDown)
	}
	for _, id := range []int{1, 17} {
		up, down, sumUp, sumDown := v56ReadInbound(t, id)
		if up != 0 || down != 0 || sumUp != 0 || sumDown != 0 {
			t.Fatalf("inbound %d: got %d/%d sum %d/%d, want all 0", id, up, down, sumUp, sumDown)
		}
	}
	// 行里存的是原邮箱（无后缀）；聚合总量 700MB。
	var rows []xray.ClientTraffic
	if err := db.Where("email = ?", v56Shared).Find(&rows).Error; err != nil {
		t.Fatalf("read rows: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows for shared: got %d, want 2", len(rows))
	}
	agg, err := s.GetClientTrafficByEmail(v56Shared)
	if err != nil || agg == nil {
		t.Fatalf("aggregate: %v %v", agg, err)
	}
	if agg.Up+agg.Down != 700*mb {
		t.Fatalf("aggregate total: got %d, want %d", agg.Up+agg.Down, 700*mb)
	}
}

// TestXrayEmailSuffix 邮箱后缀编解码：原邮箱含 "#" 时按最后一个 "#" 切分。
func TestXrayEmailSuffix(t *testing.T) {
	if got := xray.XrayEmail(20, "优化线路10"); got != "优化线路10#20" {
		t.Fatalf("XrayEmail: got %q, want 优化线路10#20", got)
	}
	em, id, ok := xray.SplitXrayEmail("优化线路10#20")
	if !ok || em != "优化线路10" || id != 20 {
		t.Fatalf("Split: got %q/%d/%v, want 优化线路10/20/true", em, id, ok)
	}
	if got := xray.StripXrayEmailSuffix("优化线路10#20"); got != "优化线路10" {
		t.Fatalf("Strip: got %q, want 优化线路10", got)
	}
	// 无后缀的原邮箱原样返回。
	if _, _, ok := xray.SplitXrayEmail("优化线路10"); ok {
		t.Fatalf("Split plain email should not be ok")
	}
	// 原邮箱本身以 "#数字" 结尾时按最后一个 "#" 切分。
	em, id, ok = xray.SplitXrayEmail("test#5#20")
	if !ok || em != "test#5" || id != 20 {
		t.Fatalf("Split test#5#20: got %q/%d/%v, want test#5/20/true", em, id, ok)
	}
}
