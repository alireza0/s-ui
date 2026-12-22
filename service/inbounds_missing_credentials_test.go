package service

import (
	"encoding/json"
	"testing"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// alice only has vless credentials, yet she is assigned to the mixed inbounds
// 2 and 3 as well: those were created for all clients at a time when she was
// disabled, and a traffic reset enabled her afterwards. bob and carol do have
// mixed credentials.
func missingCredentialsTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&model.Client{}, &model.Tls{}, &model.Inbound{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	clients := []model.Client{
		{Name: "alice", Enable: true, Inbounds: json.RawMessage(`[1,2,3]`),
			Config: json.RawMessage(`{"vless":{"name":"alice","uuid":"alice-uuid"}}`)},
		{Name: "bob", Enable: true, Inbounds: json.RawMessage(`[2]`),
			Config: json.RawMessage(`{"mixed":{"username":"bob","password":"bob-pw"}}`)},
		{Name: "carol", Enable: true, Inbounds: json.RawMessage(`[2]`),
			Config: json.RawMessage(`{"mixed":{"username":"carol","password":"carol-pw"},"vless":null}`)},
		// The panel never saves entries like these, but an imported database
		// can contain them
		{Name: "dave", Enable: true, Inbounds: json.RawMessage(`[1,2]`),
			Config: json.RawMessage(`{"mixed":"dave","vless":1}`)},
	}
	inbounds := []model.Inbound{
		{Type: "vless", Tag: "vless", Enable: true, Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":18443}`)},
		{Type: "mixed", Tag: "mixed", Enable: true, Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":18444}`)},
		{Type: "mixed", Tag: "mixed-alice", Enable: true, Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":18445}`)},
		{Type: "mixed", Tag: "mixed-nobody", Enable: true, Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":18446}`)},
	}
	for i := range inbounds {
		if err := db.Create(&inbounds[i]).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	for i := range clients {
		if err := db.Create(&clients[i]).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	return db
}

func missingCredentialsUsers(t *testing.T, inboundJson []byte) []map[string]string {
	t.Helper()
	var inbound struct {
		Users []map[string]string `json:"users"`
	}
	if err := json.Unmarshal(inboundJson, &inbound); err != nil {
		t.Fatalf("inbound %s: %v", inboundJson, err)
	}
	return inbound.Users
}

// A client that lacks credentials for the protocol of an inbound it is assigned
// to is simply not a user of it. The other clients must still get their list,
// because every user update of the inbound and every core start depend on it.
func TestAddUsersPassesOverClientsWithoutCredentials(t *testing.T) {
	db := missingCredentialsTestDB(t)
	s := &InboundService{}

	out, err := s.addUsers(db, json.RawMessage(`{"type":"mixed"}`), 2, "mixed")
	if err != nil {
		t.Fatalf("mixed: addUsers: %v", err)
	}
	users := missingCredentialsUsers(t, out)
	if len(users) != 2 || users[0]["username"] != "bob" || users[1]["username"] != "carol" {
		t.Fatalf("mixed: expected bob and carol, got %s", out)
	}

	out, err = s.addUsers(db, json.RawMessage(`{"type":"vless"}`), 1, "vless")
	if err != nil {
		t.Fatalf("vless: addUsers: %v", err)
	}
	if users = missingCredentialsUsers(t, out); len(users) != 1 || users[0]["uuid"] != "alice-uuid" {
		t.Fatalf("vless: expected alice alone, got %s", out)
	}
}

// A new inbound builds the same list from the client ids sent by the form.
func TestInitUsersPassesOverClientsWithoutCredentials(t *testing.T) {
	db := missingCredentialsTestDB(t)
	s := &InboundService{}

	out, err := s.initUsers(db, json.RawMessage(`{"type":"mixed"}`), "1,2,3,4", "mixed")
	if err != nil {
		t.Fatalf("initUsers: %v", err)
	}
	users := missingCredentialsUsers(t, out)
	if len(users) != 2 || users[0]["username"] != "bob" || users[1]["username"] != "carol" {
		t.Fatalf("expected bob and carol as the initial users, got %s", out)
	}
}

// When no other client is there, nobody is left who could log in. An empty
// list is not an answer for a mixed inbound, as the core would run it without
// authentication: the inbound has to stay out of the core, while the remaining
// inbounds are started as usual.
func TestInboundWhoseClientsHaveNoCredentialsIsLeftOut(t *testing.T) {
	db := missingCredentialsTestDB(t)
	s := &InboundService{}

	out, err := s.addUsers(db, json.RawMessage(`{"type":"mixed"}`), 3, "mixed")
	if err != errNoCredentials {
		t.Fatalf("the only client has no credentials, expected errNoCredentials, got %s, %v", out, err)
	}
	out, err = s.initUsers(db, json.RawMessage(`{"type":"mixed"}`), "1", "mixed")
	if err != errNoCredentials {
		t.Fatalf("the only initial user has no credentials, expected errNoCredentials, got %s, %v", out, err)
	}

	configs, err := s.GetAllConfig(db, 0)
	if err != nil {
		t.Fatalf("GetAllConfig: %v", err)
	}
	var tags []string
	for _, config := range configs {
		var inbound struct {
			Tag string `json:"tag"`
		}
		if err := json.Unmarshal(config, &inbound); err != nil {
			t.Fatalf("inbound %s: %v", config, err)
		}
		tags = append(tags, inbound.Tag)
	}
	// An inbound without any client keeps its place in the config
	if len(tags) != 3 || tags[0] != "vless" || tags[1] != "mixed" || tags[2] != "mixed-nobody" {
		t.Fatalf("expected all inbounds but mixed-alice, got %v", tags)
	}
}
