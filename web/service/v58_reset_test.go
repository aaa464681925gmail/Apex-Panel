package service

import (
	"os"
	"testing"

	"x-ui/database"
	"x-ui/database/model"
	"x-ui/xray"
)

// v58: bug 2 — 每日/每月开关按 (inbound_id, email) 生效；同一 email 在
// 另一入站的行不受影响。bug 3 — 全局重置后已到期行残留也清零，但不恢复
// 启用。v57 — 每月字段存在且迁移幂等。

func v58SetupDB(t *testing.T, path string) *InboundService {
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
	for _, inb := range []model.Inbound{
		{Id: 1, UserId: 1, Tag: "inbound-1", Protocol: "vless", Settings: `{"clients":[{"id":"u1","email":"shared@example.com","totalGB":0,"expiryTime":0,"reset":0,"enable":true}]}`},
		{Id: 2, UserId: 1, Tag: "inbound-2", Protocol: "vless", Settings: `{"clients":[{"id":"u1","email":"shared@example.com","totalGB":0,"expiryTime":0,"reset":0,"enable":true}]}`},
	} {
		if err := db.Create(&inb).Error; err != nil {
			t.Fatalf("create inbound %d: %v", inb.Id, err)
		}
	}
	return &InboundService{}
}

func v58SeedRow(t *testing.T, inboundId int, email string, up, down, expiry int64) {
	t.Helper()
	db := database.GetDB()
	if err := db.Create(&xray.ClientTraffic{InboundId: inboundId, Email: email, Enable: true, Up: up, Down: down, ExpiryTime: expiry}).Error; err != nil {
		t.Fatalf("seed row %d/%s: %v", inboundId, email, err)
	}
}

func TestV58ToggleScopedByInbound(t *testing.T) {
	s := v58SetupDB(t, "/tmp/v58test-toggle.db")
	db := database.GetDB()
	v58SeedRow(t, 1, "shared@example.com", 100, 200, 0)
	v58SeedRow(t, 2, "shared@example.com", 300, 400, 0)

	// 每日开关：只开入站 1 的行。
	if err := s.ToggleClientDailyReset(1, "shared@example.com", true); err != nil {
		t.Fatalf("toggle daily: %v", err)
	}
	var r1, r2 xray.ClientTraffic
	db.Where("inbound_id = ? AND email = ?", 1, "shared@example.com").First(&r1)
	db.Where("inbound_id = ? AND email = ?", 2, "shared@example.com").First(&r2)
	if !r1.DailyReset || r2.DailyReset {
		t.Fatalf("daily scoped: row1=%v row2=%v, want true/false", r1.DailyReset, r2.DailyReset)
	}
	// 每月开关：只开入站 2 的行；每日开关不受影响。
	if err := s.ToggleClientMonthlyReset(2, "shared@example.com", true); err != nil {
		t.Fatalf("toggle monthly: %v", err)
	}
	db.Where("inbound_id = ? AND email = ?", 1, "shared@example.com").First(&r1)
	db.Where("inbound_id = ? AND email = ?", 2, "shared@example.com").First(&r2)
	if !r2.MonthlyReset || r1.MonthlyReset {
		t.Fatalf("monthly scoped: row1=%v row2=%v, want false/true", r1.MonthlyReset, r2.MonthlyReset)
	}
	if !r1.DailyReset || r2.DailyReset {
		t.Fatalf("daily/monthly independent: row1 daily=%v row2 daily=%v", r1.DailyReset, r2.DailyReset)
	}
	// 日期标记同样按行隔离。
	if err := s.SetClientDailyResetDate(1, "shared@example.com", "2026-12-03"); err != nil {
		t.Fatalf("set daily date: %v", err)
	}
	if err := s.SetClientMonthlyResetDate(2, "shared@example.com", "2026-12"); err != nil {
		t.Fatalf("set monthly date: %v", err)
	}
	db.Where("inbound_id = ? AND email = ?", 1, "shared@example.com").First(&r1)
	db.Where("inbound_id = ? AND email = ?", 2, "shared@example.com").First(&r2)
	if r1.DailyResetLastDate != "2026-12-03" || r2.DailyResetLastDate != "" {
		t.Fatalf("daily date scoped: %q/%q", r1.DailyResetLastDate, r2.DailyResetLastDate)
	}
	if r2.MonthlyResetLastDate != "2026-12" || r1.MonthlyResetLastDate != "" {
		t.Fatalf("monthly date scoped: %q/%q", r1.MonthlyResetLastDate, r2.MonthlyResetLastDate)
	}
	// 不存在的 (inbound, email) 必须报错，而不是静默改 0 行。
	if err := s.ToggleClientDailyReset(1, "ghost@example.com", true); err == nil {
		t.Fatalf("toggle ghost row should fail")
	}
	// 每日/每月列表互不包含对方的行。
	daily, err := s.GetDailyResetClientTraffics()
	if err != nil {
		t.Fatalf("get daily: %v", err)
	}
	monthly, err := s.GetMonthlyResetClientTraffics()
	if err != nil {
		t.Fatalf("get monthly: %v", err)
	}
	if len(daily) != 1 || daily[0].InboundId != 1 {
		t.Fatalf("daily list: got %d rows, want 1 on inbound 1", len(daily))
	}
	if len(monthly) != 1 || monthly[0].InboundId != 2 {
		t.Fatalf("monthly list: got %d rows, want 1 on inbound 2", len(monthly))
	}
}

func TestV58GlobalResetClearsExpiredToo(t *testing.T) {
	s := v58SetupDB(t, "/tmp/v58test-global.db")
	db := database.GetDB()
	// 已到期行（expiry 过去）带残留流量且被禁用；未到期行带流量。
	expiredAt := int64(1000)
	v58SeedRow(t, 1, "old@example.com", 500, 700, expiredAt)
	v58SeedRow(t, 1, "live@example.com", 100, 200, 0)
	db.Model(&xray.ClientTraffic{}).Where("email = ?", "old@example.com").Update("enable", false)
	db.Model(&model.Inbound{}).Where("id = ?", 1).Updates(map[string]any{"up": 600, "down": 900})

	if err := s.ResetAllTraffics(); err != nil {
		t.Fatalf("ResetAllTraffics: %v", err)
	}
	if err := s.ResetAllClientTrafficsSkipExpired(); err != nil {
		t.Fatalf("ResetAllClientTrafficsSkipExpired: %v", err)
	}
	var in model.Inbound
	db.First(&in, 1)
	if in.Up != 0 || in.Down != 0 {
		t.Fatalf("inbound after global reset: %d/%d, want 0/0", in.Up, in.Down)
	}
	var rows []xray.ClientTraffic
	db.Where("inbound_id = ?", 1).Find(&rows)
	var sumUp, sumDown int64
	for _, r := range rows {
		sumUp += r.Up
		sumDown += r.Down
		if r.Email == "old@example.com" {
			// v58 bug 3: 残留清零，但不恢复启用。
			if r.Up != 0 || r.Down != 0 || r.Enable {
				t.Fatalf("expired row: got %d/%d enable=%v, want 0/0 false", r.Up, r.Down, r.Enable)
			}
		}
		if r.Email == "live@example.com" {
			if r.Up != 0 || r.Down != 0 || !r.Enable {
				t.Fatalf("live row: got %d/%d enable=%v, want 0/0 true", r.Up, r.Down, r.Enable)
			}
		}
	}
	if sumUp != 0 || sumDown != 0 {
		t.Fatalf("clients sum after global reset: %d/%d, want 0/0", sumUp, sumDown)
	}
}

func TestV58MonthlyColumnsMigrationIdempotent(t *testing.T) {
	s := v58SetupDB(t, "/tmp/v58test-mig.db")
	db := database.GetDB()
	// AutoMigrate 已建列；再跑一次 MigrationRequirements（v57 列已存在）
	// 必须幂等、不报错。
	s.MigrationRequirements()
	s.MigrationRequirements()
	var n int64
	db.Raw("SELECT COUNT(*) FROM pragma_table_info('client_traffics') WHERE name IN ('monthly_reset','monthly_reset_last_date')").Scan(&n)
	if n != 2 {
		t.Fatalf("monthly columns: got %d, want 2", n)
	}
}
