package service

import (
	"os"
	"testing"

	"x-ui/database"
	"x-ui/database/model"
	"x-ui/xray"
)

// v58 回归：apex58 试点重启后计数从 GB 级掉到 KB 级。
// 已确诊根因 A：启动迁移 MigrationSplitClientTrafficsByInbound 第 4 步
// （当期计数清零一次）只由 settings 标记键 v56_traffic_split_done 门控；
// 经 v57 线升级的线上库没有该标记，apex58 首次启动即误判为“首次升级”
// 并把 GB 级当期计数全部清零。修复：删除该清零步骤，只补记标记。
// 候选根因 B（10 秒同步把 xray 归零值覆盖写进 DB）已证伪：同步是增量
// 累加，空批次与小增量均不减少 DB 总量；另加负增量跳过加固。

const (
	v58RegGB = int64(7) << 30 // ~7.48 GB，当期 up/down 量级
)

func v58RegSetupDB(t *testing.T, path string) *InboundService {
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
	inb := model.Inbound{Id: 12, UserId: 1, Tag: "inbound-10447", Protocol: "vless",
		Settings: `{"clients":[{"id":"u1","email":"c1@example.com","totalGB":0,"expiryTime":0,"reset":0,"enable":true},{"id":"u2","email":"c2@example.com","totalGB":0,"expiryTime":0,"reset":0,"enable":true}]}`,
		Up:       v58RegGB, Down: v58RegGB + (int64(4) << 30), AllTime: v58RegGB * 3}
	if err := db.Create(&inb).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	for _, r := range []xray.ClientTraffic{
		{InboundId: 12, Email: "c1@example.com", Enable: true, Up: v58RegGB / 2, Down: v58RegGB, AllTime: v58RegGB * 2},
		{InboundId: 12, Email: "c2@example.com", Enable: true, Up: v58RegGB / 2, Down: int64(4) << 30, AllTime: v58RegGB},
	} {
		if err := db.Create(&r).Error; err != nil {
			t.Fatalf("seed row %s: %v", r.Email, err)
		}
	}
	return &InboundService{}
}

func v58RegRead(t *testing.T) (inUp, inDown, inAll, clUp, clDown, clAll int64) {
	t.Helper()
	db := database.GetDB()
	var in model.Inbound
	if err := db.First(&in, 12).Error; err != nil {
		t.Fatalf("read inbound: %v", err)
	}
	var rows []xray.ClientTraffic
	if err := db.Where("inbound_id = ?", 12).Find(&rows).Error; err != nil {
		t.Fatalf("read rows: %v", err)
	}
	for _, r := range rows {
		clUp += r.Up
		clDown += r.Down
		clAll += r.AllTime
	}
	return in.Up, in.Down, in.AllTime, clUp, clDown, clAll
}

// 候选 A-1：标记存在时启动迁移不得动计数。
func TestV58RegressionMigrationWithMarker(t *testing.T) {
	s := v58RegSetupDB(t, "/tmp/v58reg-mig-marker.db")
	db := database.GetDB()
	if err := db.Create(&model.Setting{Key: "v56_traffic_split_done", Value: "1"}).Error; err != nil {
		t.Fatalf("seed marker: %v", err)
	}
	s.MigrateDB()
	inUp, inDown, inAll, clUp, clDown, clAll := v58RegRead(t)
	if inUp != v58RegGB || inDown != v58RegGB+(int64(4)<<30) || inAll != v58RegGB*3 {
		t.Fatalf("marker present: inbound changed to %d/%d/%d, want GB-level preserved", inUp, inDown, inAll)
	}
	if clUp != v58RegGB || clDown != v58RegGB+(int64(4)<<30) || clAll != v58RegGB*3 {
		t.Fatalf("marker present: clients changed to %d/%d/%d, want GB-level preserved", clUp, clDown, clAll)
	}
}

// 候选 A-2（已确诊并修复）：标记缺失时启动迁移不得清零。
// 旧行为：MigrateDB 无标记即把 GB 级当期计数清零（zouter 试点事故）。
// 修复后：只补记标记，计数原样保留。
func TestV58RegressionMigrationWithoutMarker(t *testing.T) {
	s := v58RegSetupDB(t, "/tmp/v58reg-mig-nomarker.db")
	s.MigrateDB()
	inUp, inDown, inAll, clUp, clDown, clAll := v58RegRead(t)
	if inUp != v58RegGB || inDown != v58RegGB+(int64(4)<<30) || inAll != v58RegGB*3 {
		t.Fatalf("no marker after MigrateDB: inbound changed to %d/%d/%d, want GB-level preserved", inUp, inDown, inAll)
	}
	if clUp != v58RegGB || clDown != v58RegGB+(int64(4)<<30) || clAll != v58RegGB*3 {
		t.Fatalf("no marker after MigrateDB: clients changed to %d/%d/%d, want GB-level preserved", clUp, clDown, clAll)
	}
	// 标记应已补记，再跑一次迁移仍不得动计数（幂等）。
	s.MigrateDB()
	inUp, inDown, _, clUp, clDown, _ = v58RegRead(t)
	if inUp != v58RegGB || inDown != v58RegGB+(int64(4)<<30) || clUp != v58RegGB || clDown != v58RegGB+(int64(4)<<30) {
		t.Fatalf("second MigrateDB: counters changed to inbound %d/%d clients %d/%d", inUp, inDown, clUp, clDown)
	}
}

// 候选 B-1：模拟 xray 重启后的同步——首轮取到空批次（xray 刚起、无量），
// 再取到小增量。DB 总量不得减少，小增量正常累加。
func TestV58RegressionSyncAfterXrayRestart(t *testing.T) {
	s := v58RegSetupDB(t, "/tmp/v58reg-sync-restart.db")
	db := database.GetDB()
	if err := db.Create(&model.Setting{Key: "v56_traffic_split_done", Value: "1"}).Error; err != nil {
		t.Fatalf("seed marker: %v", err)
	}
	// xray 刚重启：首轮空批次。
	if err, _ := s.AddTraffic(nil, nil); err != nil {
		t.Fatalf("AddTraffic empty: %v", err)
	}
	inUp, inDown, inAll, clUp, clDown, clAll := v58RegRead(t)
	if inUp != v58RegGB || inDown != v58RegGB+(int64(4)<<30) || inAll != v58RegGB*3 {
		t.Fatalf("empty batch after restart: inbound changed to %d/%d/%d", inUp, inDown, inAll)
	}
	if clUp != v58RegGB || clDown != v58RegGB+(int64(4)<<30) || clAll != v58RegGB*3 {
		t.Fatalf("empty batch after restart: clients changed to %d/%d/%d", clUp, clDown, clAll)
	}
	// 随后小增量（重启后 10 秒的量，KB 级）。
	inTraffics := []*xray.Traffic{{IsInbound: true, Tag: "inbound-10447", Up: 512 << 10, Down: 1024 << 10}}
	clTraffics := []*xray.ClientTraffic{{Email: "c1@example.com", Up: 512 << 10, Down: 1024 << 10}}
	if err, _ := s.AddTraffic(inTraffics, clTraffics); err != nil {
		t.Fatalf("AddTraffic small delta: %v", err)
	}
	inUp, inDown, inAll, clUp, clDown, clAll = v58RegRead(t)
	if inUp != v58RegGB+(512<<10) || inDown != v58RegGB+(int64(4)<<30)+(1024<<10) {
		t.Fatalf("small delta: inbound=%d/%d, want GB+KB", inUp, inDown)
	}
	if inAll != v58RegGB*3+(1536<<10) {
		t.Fatalf("small delta: inbound all_time=%d, want GB+KB", inAll)
	}
	if clUp != v58RegGB+(512<<10) || clDown != v58RegGB+(int64(4)<<30)+(1024<<10) {
		t.Fatalf("small delta: clients=%d/%d, want GB+KB", clUp, clDown)
	}
	if clAll != v58RegGB*3+(1536<<10) {
		t.Fatalf("small delta: clients all_time=%d, want GB+KB", clAll)
	}
}

// 候选 B-2：正常增量累加（对照组）。
func TestV58RegressionSyncNormalIncrement(t *testing.T) {
	s := v58RegSetupDB(t, "/tmp/v58reg-sync-normal.db")
	inTraffics := []*xray.Traffic{{IsInbound: true, Tag: "inbound-10447", Up: 100 << 20, Down: 200 << 20}}
	clTraffics := []*xray.ClientTraffic{{Email: "c2@example.com", Up: 100 << 20, Down: 200 << 20}}
	if err, _ := s.AddTraffic(inTraffics, clTraffics); err != nil {
		t.Fatalf("AddTraffic: %v", err)
	}
	inUp, inDown, inAll, clUp, clDown, clAll := v58RegRead(t)
	if inUp != v58RegGB+(100<<20) || inDown != v58RegGB+(int64(4)<<30)+(200<<20) || inAll != v58RegGB*3+(300<<20) {
		t.Fatalf("normal increment: inbound=%d/%d/%d", inUp, inDown, inAll)
	}
	if clUp != v58RegGB+(100<<20) || clDown != v58RegGB+(int64(4)<<30)+(200<<20) || clAll != v58RegGB*3+(300<<20) {
		t.Fatalf("normal increment: clients=%d/%d/%d", clUp, clDown, clAll)
	}
}

// 加固：负增量（异常取数）不得扣减 DB 总量，入站与客户端均跳过。
func TestV58RegressionSyncNegativeDeltaIgnored(t *testing.T) {
	s := v58RegSetupDB(t, "/tmp/v58reg-sync-neg.db")
	inTraffics := []*xray.Traffic{{IsInbound: true, Tag: "inbound-10447", Up: -100, Down: -200}}
	clTraffics := []*xray.ClientTraffic{{Email: "c1@example.com", Up: -100, Down: -200}}
	if err, _ := s.AddTraffic(inTraffics, clTraffics); err != nil {
		t.Fatalf("AddTraffic: %v", err)
	}
	inUp, inDown, inAll, clUp, clDown, clAll := v58RegRead(t)
	if inUp != v58RegGB || inDown != v58RegGB+(int64(4)<<30) || inAll != v58RegGB*3 {
		t.Fatalf("negative delta: inbound changed to %d/%d/%d, want preserved", inUp, inDown, inAll)
	}
	if clUp != v58RegGB || clDown != v58RegGB+(int64(4)<<30) || clAll != v58RegGB*3 {
		t.Fatalf("negative delta: clients changed to %d/%d/%d, want preserved", clUp, clDown, clAll)
	}
}
