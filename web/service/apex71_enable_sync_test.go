package service

import (
	"encoding/json"
	"os"
	"testing"

	"x-ui/database"
	"x-ui/database/model"
	"x-ui/xray"
)

// apex71: auto-disable (quota exhausted, quotaThrottle=false) must sync
// settings clients[].enable=false; stock rows already disabled with
// settings still true must be reconciled; reset must sync back to true.
func TestApex71EnableSync(t *testing.T) {
	path := "/tmp/apex71-test.db"
	os.Remove(path)
	if err := database.InitDB(path); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { database.CloseDB(); os.Remove(path) })
	db := database.GetDB()
	inb := model.Inbound{Id: 20, UserId: 1, Tag: "inbound-10448", Protocol: "vless", Enable: true,
		Settings: `{"clients":[{"id":"u1","email":"licorne@example.com","totalGB":100,"expiryTime":0,"reset":0,"enable":true,"quotaThrottle":false},{"id":"u2","email":"stock@example.com","totalGB":100,"expiryTime":0,"reset":0,"enable":true,"quotaThrottle":false}]}`}
	if err := db.Create(&inb).Error; err != nil {
		t.Fatal(err)
	}
	// licorne: over quota, still enabled -> auto-disable path
	// stock: over quota, already disabled in traffic, settings still true
	rows := []xray.ClientTraffic{
		{InboundId: 20, Email: "licorne@example.com", Enable: true, Up: 60, Down: 50, Total: 100},
		{InboundId: 20, Email: "stock@example.com", Enable: false, Up: 60, Down: 50, Total: 100},
	}
	for _, r := range rows {
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	svc := &InboundService{}
	tx := db.Begin()
	if _, _, err := svc.disableInvalidClients(tx); err != nil {
		tx.Rollback()
		t.Fatalf("disableInvalidClients: %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	settingsEnable := func(email string) bool {
		var got model.Inbound
		if err := db.First(&got, 20).Error; err != nil {
			t.Fatal(err)
		}
		var settings map[string]any
		json.Unmarshal([]byte(got.Settings), &settings)
		for _, c := range settings["clients"].([]any) {
			cm := c.(map[string]any)
			if cm["email"] == email {
				return cm["enable"].(bool)
			}
		}
		t.Fatalf("client %s not in settings", email)
		return false
	}
	trafficEnable := func(email string) bool {
		var tr xray.ClientTraffic
		if err := db.Where("inbound_id=20 AND email=?", email).First(&tr).Error; err != nil {
			t.Fatal(err)
		}
		return tr.Enable
	}
	if trafficEnable("licorne@example.com") || settingsEnable("licorne@example.com") {
		t.Fatal("licorne: both enables must be false after auto-disable")
	}
	if settingsEnable("stock@example.com") {
		t.Fatal("stock: settings enable must be reconciled to false")
	}
	// reset recovery syncs back to true
	if err := svc.ResetSingleClientTrafficByInbound(20, "licorne@example.com"); err != nil {
		t.Fatal(err)
	}
	if !trafficEnable("licorne@example.com") || !settingsEnable("licorne@example.com") {
		t.Fatal("licorne: both enables must be true after reset")
	}
}
