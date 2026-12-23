package job

import (
	"os"
	"testing"
	"time"

	"x-ui/database"
	"x-ui/database/model"
	"x-ui/web/service"
	"x-ui/xray"

	"github.com/robfig/cron/v3"
)

// v57/v58: 每日与每月重置任务只清各自开关的行、按 (inbound, email) 逐行清，
// 互不影响；同月/同日幂等；每月任务定在每月 1 号北京时间 00:00。

func resetJobSetupDB(t *testing.T, path string) {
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
		{Id: 1, UserId: 1, Tag: "inbound-1", Protocol: "vless", Settings: `{"clients":[{"id":"u1","email":"daily@example.com","totalGB":0,"expiryTime":0,"reset":0,"enable":true},{"id":"u2","email":"monthly@example.com","totalGB":0,"expiryTime":0,"reset":0,"enable":true}]}`},
		{Id: 2, UserId: 1, Tag: "inbound-2", Protocol: "vless", Settings: `{"clients":[{"id":"u1","email":"daily@example.com","totalGB":0,"expiryTime":0,"reset":0,"enable":true},{"id":"u2","email":"monthly@example.com","totalGB":0,"expiryTime":0,"reset":0,"enable":true}]}`},
	} {
		if err := db.Create(&inb).Error; err != nil {
			t.Fatalf("create inbound %d: %v", inb.Id, err)
		}
	}
	seed := func(inboundId int, email string, up, down int64, daily, monthly bool) {
		if err := db.Create(&xray.ClientTraffic{InboundId: inboundId, Email: email, Enable: true, Up: up, Down: down, DailyReset: daily, MonthlyReset: monthly}).Error; err != nil {
			t.Fatalf("seed %d/%s: %v", inboundId, email, err)
		}
	}
	seed(1, "daily@example.com", 100, 200, true, false)
	seed(2, "daily@example.com", 300, 400, false, false)
	seed(1, "monthly@example.com", 500, 600, false, true)
	seed(2, "monthly@example.com", 700, 800, false, false)
	db.Model(&model.Inbound{}).Where("id = ?", 1).Updates(map[string]any{"up": 600, "down": 800})
	db.Model(&model.Inbound{}).Where("id = ?", 2).Updates(map[string]any{"up": 1000, "down": 1200})
}

func resetJobReadRow(t *testing.T, inboundId int, email string) *xray.ClientTraffic {
	t.Helper()
	var r xray.ClientTraffic
	if err := database.GetDB().Where("inbound_id = ? AND email = ?", inboundId, email).First(&r).Error; err != nil {
		t.Fatalf("read %d/%s: %v", inboundId, email, err)
	}
	return &r
}

func resetJobReadInbound(t *testing.T, id int) (up, down int64) {
	t.Helper()
	var in model.Inbound
	if err := database.GetDB().First(&in, id).Error; err != nil {
		t.Fatalf("read inbound %d: %v", id, err)
	}
	return in.Up, in.Down
}

func TestMonthlyAndDailyJobsIndependent(t *testing.T) {
	resetJobSetupDB(t, "/tmp/v58test-jobs.db")
	daily := &DailyResetTrafficJob{inboundService: service.InboundService{}, xrayService: service.XrayService{}}
	monthly := &MonthlyResetTrafficJob{inboundService: service.InboundService{}, xrayService: service.XrayService{}}

	// 每日任务：只清 daily_reset=1 的行（入站 1 的 daily），同 email 在
	// 入站 2 的行（未开）和 monthly 行都不动。
	daily.resetPerClientForDate("2026-12-03", "test", false)
	if r := resetJobReadRow(t, 1, "daily@example.com"); r.Up != 0 || r.Down != 0 || r.DailyResetLastDate != "2026-12-03" {
		t.Fatalf("daily row: got %d/%d date=%q, want 0/0 2026-12-03", r.Up, r.Down, r.DailyResetLastDate)
	}
	if r := resetJobReadRow(t, 2, "daily@example.com"); r.Up != 300 || r.Down != 400 {
		t.Fatalf("same email other inbound touched by daily: %d/%d, want 300/400", r.Up, r.Down)
	}
	if r := resetJobReadRow(t, 1, "monthly@example.com"); r.Up != 500 || r.Down != 600 {
		t.Fatalf("monthly row touched by daily: %d/%d, want 500/600", r.Up, r.Down)
	}
	if up, down := resetJobReadInbound(t, 1); up != 500 || down != 600 {
		t.Fatalf("inbound 1 after daily: %d/%d, want 500/600", up, down)
	}
	// 同日再跑一次：幂等，不再清（monthly 行的 500/600 还在）。
	daily.resetPerClientForDate("2026-12-03", "test", false)
	if up, down := resetJobReadInbound(t, 1); up != 500 || down != 600 {
		t.Fatalf("inbound 1 after daily repeat: %d/%d, want 500/600", up, down)
	}

	// 每月任务：只清 monthly_reset=1 的行，daily 行（已是 0）和同 email
	// 在入站 2 的行都不动。
	monthly.resetPerClientForMonth("2026-12", "test", false)
	if r := resetJobReadRow(t, 1, "monthly@example.com"); r.Up != 0 || r.Down != 0 || r.MonthlyResetLastDate != "2026-12" {
		t.Fatalf("monthly row: got %d/%d month=%q, want 0/0 2026-12", r.Up, r.Down, r.MonthlyResetLastDate)
	}
	if r := resetJobReadRow(t, 2, "monthly@example.com"); r.Up != 700 || r.Down != 800 {
		t.Fatalf("same email other inbound touched by monthly: %d/%d, want 700/800", r.Up, r.Down)
	}
	if up, down := resetJobReadInbound(t, 1); up != 0 || down != 0 {
		t.Fatalf("inbound 1 after monthly: %d/%d, want 0/0", up, down)
	}
	if up, down := resetJobReadInbound(t, 2); up != 1000 || down != 1200 {
		t.Fatalf("inbound 2 changed: %d/%d, want 1000/1200", up, down)
	}
	// 同月再跑一次：幂等。
	monthly.resetPerClientForMonth("2026-12", "test", false)
	if up, down := resetJobReadInbound(t, 2); up != 1000 || down != 1200 {
		t.Fatalf("inbound 2 after monthly repeat: %d/%d, want 1000/1200", up, down)
	}
}

func TestMonthlyCatchUpSkipsFreshRows(t *testing.T) {
	resetJobSetupDB(t, "/tmp/v58test-catchup.db")
	db := database.GetDB()
	// 刚开每月重置、从未跑过（lastDate 为空）的行：补跑跳过。
	if err := db.Create(&xray.ClientTraffic{InboundId: 1, Email: "fresh@example.com", Enable: true, Up: 50, Down: 60, MonthlyReset: true}).Error; err != nil {
		t.Fatal(err)
	}
	// 上月跑过、本月错过的行：补跑应清。
	if err := db.Create(&xray.ClientTraffic{InboundId: 1, Email: "missed@example.com", Enable: true, Up: 70, Down: 80, MonthlyReset: true, MonthlyResetLastDate: "2026-11"}).Error; err != nil {
		t.Fatal(err)
	}
	monthly := &MonthlyResetTrafficJob{inboundService: service.InboundService{}, xrayService: service.XrayService{}}
	monthly.resetPerClientForMonth("2026-12", "catch-up", true)
	if r := resetJobReadRow(t, 1, "fresh@example.com"); r.Up != 50 || r.Down != 60 {
		t.Fatalf("fresh row reset by catch-up: %d/%d, want 50/60", r.Up, r.Down)
	}
	if r := resetJobReadRow(t, 1, "missed@example.com"); r.Up != 0 || r.Down != 0 || r.MonthlyResetLastDate != "2026-12" {
		t.Fatalf("missed row not caught up: %d/%d month=%q", r.Up, r.Down, r.MonthlyResetLastDate)
	}
}

func TestMergeTrafficsRetry(t *testing.T) {
	// v58 bug 6: 写库失败暂存的增量与下轮新量按 tag/email 合并相加。
	a := []*xray.Traffic{{Tag: "inbound-1", IsInbound: true, Up: 100, Down: 200}}
	b := []*xray.Traffic{{Tag: "inbound-1", IsInbound: true, Up: 50, Down: 60}, {Tag: "inbound-2", IsInbound: true, Up: 7, Down: 8}}
	m := mergeTraffics(a, b)
	if len(m) != 2 || m[0].Up != 150 || m[0].Down != 260 || m[1].Up != 7 {
		t.Fatalf("mergeTraffics: %+v", m)
	}
	ca := []*xray.ClientTraffic{{Email: "a@x.com", Up: 10, Down: 20}}
	cb := []*xray.ClientTraffic{{Email: "a@x.com", Up: 5, Down: 5}, {Email: "b@x.com", Up: 1, Down: 1}}
	mc := mergeClientTraffics(ca, cb)
	if len(mc) != 2 || mc[0].Up != 15 || mc[0].Down != 25 || mc[1].Up != 1 {
		t.Fatalf("mergeClientTraffics: %+v", mc)
	}
}

func TestMonthlyCronScheduleIsFirstOfMonth(t *testing.T) {
	parser := cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	sched, err := parser.Parse("0 0 0 1 * *")
	if err != nil {
		t.Fatalf("parse monthly cron: %v", err)
	}
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Shanghai: %v", err)
	}
	// 12 月 15 日 10:00 之后，下一次触发必须是 2027-01-01 00:00。
	next := sched.Next(time.Date(2026, 12, 15, 10, 0, 0, 0, shanghai))
	want := time.Date(2027, 1, 1, 0, 0, 0, 0, shanghai)
	if !next.Equal(want) {
		t.Fatalf("monthly next: got %v, want %v", next, want)
	}
	// 12 月 1 日 00:00 之前，下一次触发就是当月 1 号 00:00。
	next = sched.Next(time.Date(2026, 12, 1, 0, 0, 0, 0, shanghai).Add(-time.Second))
	if !next.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, shanghai)) {
		t.Fatalf("monthly next before 1st: got %v", next)
	}
}

// apex70 regression: global switch off (default) but clients have
// daily/monthly reset enabled -> Run() must self-heal the global switch
// on and actually reset, instead of silently doing nothing.
func TestResetJobsSelfHealGlobalSwitch(t *testing.T) {
	resetJobSetupDB(t, "/tmp/v70test-selfheal.db")
	var setting service.SettingService
	if on, err := setting.GetDailyResetTrafficEnabled(); err != nil || on {
		t.Fatalf("daily global before: on=%v err=%v, want false/nil", on, err)
	}
	if on, err := setting.GetMonthlyResetTrafficEnabled(); err != nil || on {
		t.Fatalf("monthly global before: on=%v err=%v, want false/nil", on, err)
	}
	daily := &DailyResetTrafficJob{inboundService: service.InboundService{}, xrayService: service.XrayService{}}
	monthly := &MonthlyResetTrafficJob{inboundService: service.InboundService{}, xrayService: service.XrayService{}}
	daily.Run()
	if r := resetJobReadRow(t, 1, "daily@example.com"); r.Up != 0 || r.Down != 0 || r.DailyResetLastDate != shanghaiToday() {
		t.Fatalf("daily self-heal row: %d/%d date=%q", r.Up, r.Down, r.DailyResetLastDate)
	}
	if on, err := setting.GetDailyResetTrafficEnabled(); err != nil || !on {
		t.Fatalf("daily global after Run: on=%v err=%v, want true/nil", on, err)
	}
	monthly.Run()
	if r := resetJobReadRow(t, 1, "monthly@example.com"); r.Up != 0 || r.Down != 0 || r.MonthlyResetLastDate != shanghaiThisMonth() {
		t.Fatalf("monthly self-heal row: %d/%d month=%q", r.Up, r.Down, r.MonthlyResetLastDate)
	}
	if on, err := setting.GetMonthlyResetTrafficEnabled(); err != nil || !on {
		t.Fatalf("monthly global after Run: on=%v err=%v, want true/nil", on, err)
	}
	// Rows without the per-client flag stay untouched.
	if r := resetJobReadRow(t, 2, "daily@example.com"); r.Up != 300 || r.Down != 400 {
		t.Fatalf("unflagged row touched: %d/%d, want 300/400", r.Up, r.Down)
	}
}
