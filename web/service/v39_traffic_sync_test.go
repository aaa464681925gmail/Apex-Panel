package service

import (
	"os"
	"testing"

	"x-ui/database"
	"x-ui/database/model"
	"x-ui/xray"
)

// v39: single-client reset subtracts from inbound; single-inbound reset
// zeroes inbound AND all its clients. Temp DB only, never a live panel DB.
func TestV39TrafficSync(t *testing.T) {
	path := "/tmp/v39test.db"
	os.Remove(path)
	if err := database.InitDB(path); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	defer database.CloseDB()
	db := database.GetDB()
	s := &InboundService{}

	gb := int64(1024 * 1024 * 1024)
	mk := func(inboundUp, inboundDown, aUp, aDown, bUp, bDown int64) {
		db.Exec("DELETE FROM client_traffics")
		db.Exec("DELETE FROM inbounds")
		if err := db.Create(&model.Inbound{Id: 2, UserId: 1, Up: inboundUp, Down: inboundDown, Tag: "inbound-2", Protocol: "vless"}).Error; err != nil {
			t.Fatalf("create inbound: %v", err)
		}
		for _, c := range []xray.ClientTraffic{
			{InboundId: 2, Email: "client1", Enable: true, Up: aUp, Down: aDown},
			{InboundId: 2, Email: "client2", Enable: true, Up: bUp, Down: bDown},
		} {
			if err := db.Create(&c).Error; err != nil {
				t.Fatalf("create client: %v", err)
			}
		}
	}
	read := func() (iu, idown, aUp, aDown, bUp, bDown int64) {
		var in model.Inbound
		db.First(&in, 2)
		var a, b xray.ClientTraffic
		db.Where("email = ?", "client1").First(&a)
		db.Where("email = ?", "client2").First(&b)
		return in.Up, in.Down, a.Up, a.Down, b.Up, b.Down
	}

	// Case 1: client1 + client2 reset, inbound must drop by exactly 2 GB
	// (here: client1 0.5G up + 0.5G down, client2 0.5G up + 0.5G down).
	mk(gb, gb, gb/2, gb/2, gb/2, gb/2)
	if _, err := s.ResetClientTraffic(2, "client1"); err != nil {
		t.Fatalf("reset client1: %v", err)
	}
	if _, err := s.ResetClientTraffic(2, "client2"); err != nil {
		t.Fatalf("reset client2: %v", err)
	}
	iu, idown, aUp, aDown, bUp, bDown := read()
	if iu != 0 || idown != 0 || aUp != 0 || aDown != 0 || bUp != 0 || bDown != 0 {
		t.Fatalf("client resets: inbound=%d/%d client1=%d/%d client2=%d/%d, want all 0", iu, idown, aUp, aDown, bUp, bDown)
	}

	// Case 2: single-inbound reset zeroes inbound AND all clients.
	mk(gb, 2*gb, gb/2, gb, gb/2, gb)
	if err := s.ResetSingleInboundTraffic(2); err != nil {
		t.Fatalf("reset inbound: %v", err)
	}
	iu, idown, aUp, aDown, bUp, bDown = read()
	if iu != 0 || idown != 0 || aUp != 0 || aDown != 0 || bUp != 0 || bDown != 0 {
		t.Fatalf("inbound reset: inbound=%d/%d client1=%d/%d client2=%d/%d, want all 0", iu, idown, aUp, aDown, bUp, bDown)
	}

	// Case 3: inbound reset must not touch another inbound's clients.
	mk(gb, gb, gb/2, gb/2, gb/2, gb/2)
	if err := db.Create(&model.Inbound{Id: 3, UserId: 1, Up: gb, Down: gb, Tag: "inbound-3", Protocol: "vless"}).Error; err != nil {
		t.Fatalf("create inbound 3: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: 3, Email: "other", Enable: true, Up: gb, Down: gb}).Error; err != nil {
		t.Fatalf("create other client: %v", err)
	}
	if err := s.ResetSingleInboundTraffic(2); err != nil {
		t.Fatalf("reset inbound 2: %v", err)
	}
	var other xray.ClientTraffic
	db.Where("email = ?", "other").First(&other)
	if other.Up != gb || other.Down != gb {
		t.Fatalf("other inbound client changed: %d/%d, want %d/%d", other.Up, other.Down, gb, gb)
	}

	// Case 4: daily per-client auto-reset (the job calls this) must
	// also subtract from the inbound, same as a manual client reset.
	mk(gb, gb, gb/2, gb/2, gb/2, gb/2)
	if err := s.ResetSingleClientTraffic("client1"); err != nil {
		t.Fatalf("daily reset client1: %v", err)
	}
	iu, idown, aUp, aDown, bUp, bDown = read()
	if iu != gb/2 || idown != gb/2 || aUp != 0 || aDown != 0 || bUp != gb/2 || bDown != gb/2 {
		t.Fatalf("daily reset: inbound=%d/%d client1=%d/%d client2=%d/%d, want inbound %d/%d, client1 0/0, client2 %d/%d", iu, idown, aUp, aDown, bUp, bDown, gb/2, gb/2, gb/2, gb/2)
	}
}
