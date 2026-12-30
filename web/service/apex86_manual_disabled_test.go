package service

import (
	"testing"

	"x-ui/database"
	"x-ui/database/model"
	"x-ui/xray"
)

// apex86: manually disabled clients (panel toggle off) must not be
// resurrected by daily/monthly reset, bulk reset, or stock backfill
// misclassification. Auto-disabled (over quota) clients still restore.

func TestApex86ManualDisabledSurvivesReset(t *testing.T) {
	s := v58SetupDB(t, "/tmp/apex86test-reset.db")
	db := database.GetDB()
	// manual: disabled + manual flag, daily reset on, has traffic
	db.Create(&xray.ClientTraffic{InboundId: 1, Email: "manual@example.com", Enable: false, ManualDisabled: true, Up: 100, Down: 200, DailyReset: true})
	// auto: disabled over quota, no manual flag
	db.Create(&xray.ClientTraffic{InboundId: 1, Email: "auto@example.com", Enable: false, Up: 100, Down: 200, Total: 300, DailyReset: true})

	if err := s.ResetSingleClientTraffic("manual@example.com"); err != nil {
		t.Fatalf("reset manual: %v", err)
	}
	if err := s.ResetSingleClientTraffic("auto@example.com"); err != nil {
		t.Fatalf("reset auto: %v", err)
	}
	var m, a xray.ClientTraffic
	db.Where("email = ?", "manual@example.com").First(&m)
	db.Where("email = ?", "auto@example.com").First(&a)
	if m.Enable || m.Up != 0 || m.Down != 0 {
		t.Fatalf("manual row after reset: enable=%v %d/%d, want false 0/0", m.Enable, m.Up, m.Down)
	}
	if !a.Enable || a.Up != 0 || a.Down != 0 {
		t.Fatalf("auto row after reset: enable=%v %d/%d, want true 0/0", a.Enable, a.Up, a.Down)
	}
	// bulk reset also respects manual
	db.Model(&xray.ClientTraffic{}).Where("email = ?", "auto@example.com").Update("enable", false)
	if err := s.ResetAllClientTrafficsSkipExpired(); err != nil {
		t.Fatalf("bulk reset: %v", err)
	}
	db.Where("email = ?", "manual@example.com").First(&m)
	db.Where("email = ?", "auto@example.com").First(&a)
	if m.Enable {
		t.Fatalf("manual row resurrected by bulk reset")
	}
	if !a.Enable {
		t.Fatalf("auto row not restored by bulk reset")
	}
}

func TestApex86BackfillMarksManualOnly(t *testing.T) {
	s := v58SetupDB(t, "/tmp/apex86test-backfill.db")
	db := database.GetDB()
	// inbound 1 settings: shared enabled; add disabled clients
	db.Model(&model.Inbound{}).Where("id = ?", 1).Update("settings",
		`{"clients":[{"id":"u1","email":"manual@example.com","enable":false},{"id":"u2","email":"over@example.com","enable":false},{"id":"u3","email":"guard@example.com","enable":true}]}`)
	db.Create(&xray.ClientTraffic{InboundId: 1, Email: "manual@example.com", Enable: false, Up: 10, Down: 10, Total: 1000})
	db.Create(&xray.ClientTraffic{InboundId: 1, Email: "over@example.com", Enable: false, Up: 600, Down: 600, Total: 1000})
	db.Create(&xray.ClientTraffic{InboundId: 1, Email: "guard@example.com", Enable: false, Up: 10, Down: 10, Total: 1000})
	s.MigrationRequirements()
	var m, o, g xray.ClientTraffic
	db.Where("email = ?", "manual@example.com").First(&m)
	db.Where("email = ?", "over@example.com").First(&o)
	db.Where("email = ?", "guard@example.com").First(&g)
	if !m.ManualDisabled {
		t.Fatalf("manual stock row not marked")
	}
	if o.ManualDisabled {
		t.Fatalf("over-quota auto row wrongly marked manual")
	}
	if g.ManualDisabled {
		t.Fatalf("guard-disabled row (settings on) wrongly marked manual")
	}
}
