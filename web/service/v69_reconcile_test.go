package service

import (
	"os"
	"testing"

	"x-ui/database"
	"x-ui/database/model"
	"x-ui/xray"
)

// v69: 入站 up/down 每次同步后强制等于名下客户端合计。
// 历史漂移（入站 100/100、客户端合计 30/40）在第一个同步周期对齐；
// 未归属残差只进 all_time，不再留在入站 up/down。

func v69SetupDB(t *testing.T, path string) *InboundService {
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
	// 入站 12：历史漂移，入站 100/100，客户端合计 30/40。
	inb := model.Inbound{Id: 12, UserId: 1, Tag: "inbound-10447", Protocol: "vless", Enable: true,
		Settings: `{"clients":[{"id":"u1","email":"c1@example.com","totalGB":0,"expiryTime":0,"reset":0,"enable":true},{"id":"u2","email":"c2@example.com","totalGB":0,"expiryTime":0,"reset":0,"enable":true}]}`,
		Up:       100, Down: 100, AllTime: 1000}
	if err := db.Create(&inb).Error; err != nil {
		t.Fatalf("create inbound 12: %v", err)
	}
	// 入站 13：无客户端行，入站有量。
	inb2 := model.Inbound{Id: 13, UserId: 1, Tag: "inbound-10448", Protocol: "vless", Enable: true,
		Settings: `{"clients":[]}`, Up: 50, Down: 60, AllTime: 500}
	if err := db.Create(&inb2).Error; err != nil {
		t.Fatalf("create inbound 13: %v", err)
	}
	for _, r := range []xray.ClientTraffic{
		{InboundId: 12, Email: "c1@example.com", Enable: true, Up: 10, Down: 15, AllTime: 100},
		{InboundId: 12, Email: "c2@example.com", Enable: true, Up: 20, Down: 25, AllTime: 200},
	} {
		if err := db.Create(&r).Error; err != nil {
			t.Fatalf("seed row %s: %v", r.Email, err)
		}
	}
	return &InboundService{}
}

func v69ReadInbound(t *testing.T, id int) (up, down, all int64) {
	t.Helper()
	var in model.Inbound
	if err := database.GetDB().First(&in, id).Error; err != nil {
		t.Fatalf("read inbound %d: %v", id, err)
	}
	return in.Up, in.Down, in.AllTime
}

func v69ClientSum(t *testing.T, id int) (up, down int64) {
	t.Helper()
	var rows []xray.ClientTraffic
	if err := database.GetDB().Where("inbound_id = ?", id).Find(&rows).Error; err != nil {
		t.Fatalf("read rows %d: %v", id, err)
	}
	for _, r := range rows {
		up += r.Up
		down += r.Down
	}
	return up, down
}

// 含残差的同步：xray 入站增量 50/70，客户端只归属 10/10。
// 同步后入站必须等于客户端合计 40/50，all_time 增加 xray 增量 120。
func TestV69ReconcileAlignsInboundToClientSum(t *testing.T) {
	s := v69SetupDB(t, "/tmp/v69-reconcile.db")
	inTraffics := []*xray.Traffic{{IsInbound: true, Tag: "inbound-10447", Up: 50, Down: 70}}
	clTraffics := []*xray.ClientTraffic{{Email: "c1@example.com", Up: 10, Down: 10}}
	if err, _ := s.AddTraffic(inTraffics, clTraffics); err != nil {
		t.Fatalf("AddTraffic: %v", err)
	}
	up, down, all := v69ReadInbound(t, 12)
	clUp, clDown := v69ClientSum(t, 12)
	if up != clUp || down != clDown {
		t.Fatalf("inbound %d/%d != client sum %d/%d", up, down, clUp, clDown)
	}
	if up != 40 || down != 50 {
		t.Fatalf("inbound=%d/%d, want 40/50", up, down)
	}
	if all != 1120 {
		t.Fatalf("all_time=%d, want 1120 (1000 + xray delta 120)", all)
	}
	// 无客户端行入站归零，all_time 不动。
	up2, down2, all2 := v69ReadInbound(t, 13)
	if up2 != 0 || down2 != 0 || all2 != 500 {
		t.Fatalf("empty inbound=%d/%d all=%d, want 0/0/500", up2, down2, all2)
	}
}

// 空批次同步也对齐历史漂移（升级后第一个周期）。
func TestV69ReconcileEmptyBatch(t *testing.T) {
	s := v69SetupDB(t, "/tmp/v69-empty.db")
	if err, _ := s.AddTraffic(nil, nil); err != nil {
		t.Fatalf("AddTraffic empty: %v", err)
	}
	up, down, all := v69ReadInbound(t, 12)
	if up != 30 || down != 40 || all != 1000 {
		t.Fatalf("inbound=%d/%d all=%d, want 30/40/1000", up, down, all)
	}
}

// 单客户端重置后仍相等。
func TestV69ReconcileAfterClientReset(t *testing.T) {
	s := v69SetupDB(t, "/tmp/v69-reset.db")
	if err, _ := s.AddTraffic(nil, nil); err != nil {
		t.Fatalf("AddTraffic empty: %v", err)
	}
	if err := s.ResetSingleClientTrafficByInbound(12, "c1@example.com"); err != nil {
		t.Fatalf("ResetSingleClientTrafficByInbound: %v", err)
	}
	if err, _ := s.AddTraffic(nil, nil); err != nil {
		t.Fatalf("AddTraffic after reset: %v", err)
	}
	up, down, _ := v69ReadInbound(t, 12)
	clUp, clDown := v69ClientSum(t, 12)
	if up != clUp || down != clDown {
		t.Fatalf("after reset inbound %d/%d != client sum %d/%d", up, down, clUp, clDown)
	}
	if up != 20 || down != 25 {
		t.Fatalf("after reset inbound=%d/%d, want 20/25", up, down)
	}
}
