package service

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
)

// The global reset now updates users in place instead of restarting the core,
// so it must report the inbounds whose user lists changed: those of the
// clients it re-enabled, and only those. #1278
func TestResetAllClientsTrafficReturnsReenabledInbounds(t *testing.T) {
	db := settingTestDB(t)
	clients := []model.Client{
		{Name: "depleted", Enable: true, Volume: 15, Up: 10, Down: 10, Inbounds: json.RawMessage(`[1,2]`)},
		{Name: "active", Enable: true, Up: 5, Inbounds: json.RawMessage(`[3]`)},
		{Name: "idle", Enable: true, Inbounds: json.RawMessage(`[4]`)},
	}
	for i := range clients {
		clients[i].Config = json.RawMessage(`{}`)
		clients[i].Links = json.RawMessage(`[]`)
		if err := db.Create(&clients[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Created enabled, then disabled: a false bool is GORM's zero value and
	// would be replaced by the column default on create.
	if err := db.Model(model.Client{}).Where("name = ?", "depleted").Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}

	ids, err := (&ClientService{}).ResetAllClientsTraffic()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0]+ids[1] != 3 {
		t.Errorf("expected inbounds [1 2] of the re-enabled client, got %v", ids)
	}

	var stored []model.Client
	if err := db.Order("id").Find(&stored).Error; err != nil {
		t.Fatal(err)
	}
	for _, c := range stored {
		if !c.Enable || c.Up+c.Down != 0 {
			t.Errorf("%s: expected enabled with zero traffic, got enable=%v up=%d down=%d", c.Name, c.Enable, c.Up, c.Down)
		}
	}
	if stored[0].TotalUp != 10 || stored[0].TotalDown != 10 {
		t.Errorf("depleted: traffic must accumulate into the totals, got %d/%d", stored[0].TotalUp, stored[0].TotalDown)
	}
}

// A disabled client is not necessarily a depleted one: the operator may have
// turned it off, or it may have expired. Resetting the traffic only undoes
// depletion, so the other two must stay disabled and out of their inbounds.
func TestResetAllClientsTrafficKeepsOthersDisabled(t *testing.T) {
	db := settingTestDB(t)
	past := time.Now().Unix() - 3600
	clients := []model.Client{
		{Name: "depleted", Enable: true, Volume: 15, Up: 10, Down: 10, Inbounds: json.RawMessage(`[1]`)},
		{Name: "switched-off", Enable: true, Up: 10, Down: 10, Inbounds: json.RawMessage(`[2]`)},
		{Name: "switched-off-limited", Enable: true, Volume: 100, Up: 10, Down: 10, Inbounds: json.RawMessage(`[3]`)},
		{Name: "switched-off-idle", Enable: true, Inbounds: json.RawMessage(`[4]`)},
		{Name: "expired", Enable: true, Volume: 15, Up: 10, Down: 10, Expiry: past, Inbounds: json.RawMessage(`[5]`)},
	}
	for i := range clients {
		clients[i].Config = json.RawMessage(`{}`)
		clients[i].Links = json.RawMessage(`[]`)
		if err := db.Create(&clients[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Model(model.Client{}).Where("1 = 1").Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}

	ids, err := (&ClientService{}).ResetAllClientsTraffic()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != 1 {
		t.Errorf("expected only inbound 1 of the depleted client, got %v", ids)
	}

	var stored []model.Client
	if err := db.Order("id").Find(&stored).Error; err != nil {
		t.Fatal(err)
	}
	for _, c := range stored {
		if want := c.Name == "depleted"; c.Enable != want {
			t.Errorf("%s: enable = %v after the reset, want %v", c.Name, c.Enable, want)
		}
		if c.Up+c.Down != 0 {
			t.Errorf("%s: traffic was not reset: up=%d down=%d", c.Name, c.Up, c.Down)
		}
	}
}
