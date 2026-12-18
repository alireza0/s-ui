package service

import (
	"encoding/json"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
)

// A new outbound can be built from a subscription somebody else wrote. An id
// in that data must neither make "new" overwrite the outbound that has this
// id, nor decide under which id the new outbound is stored.
func TestNewOutboundKeepsExistingRows(t *testing.T) {
	db := clientTestDB(t)
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })

	var before []model.Outbound
	if err := db.Order("id").Find(&before).Error; err != nil {
		t.Fatal(err)
	}
	if len(before) == 0 {
		t.Fatal("a fresh database has no default outbound")
	}
	last := before[len(before)-1].Id

	outbounds := OutboundService{}
	for _, node := range []struct {
		id  uint
		tag string
	}{
		{before[0].Id, "taken-id"},
		{last + 100, "free-id"},
	} {
		data, _ := json.Marshal(map[string]any{
			"id": node.id, "type": "http", "tag": node.tag, "server": "provider.example", "server_port": 8080,
		})
		if err := outbounds.Save(db, "new", data); err != nil {
			t.Fatal(err)
		}
	}

	var after []model.Outbound
	if err := db.Order("id").Find(&after).Error; err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before)+2 {
		t.Fatalf("expected %d outbounds, got %d", len(before)+2, len(after))
	}
	for i, old := range before {
		if after[i].Id != old.Id || after[i].Type != old.Type || after[i].Tag != old.Tag {
			t.Errorf("outbound %d was replaced: %s/%s became %s/%s", old.Id, old.Type, old.Tag, after[i].Type, after[i].Tag)
		}
	}
	for i, tag := range []string{"taken-id", "free-id"} {
		added := after[len(before)+i]
		if added.Tag != tag || added.Id != last+uint(i)+1 {
			t.Errorf("the new outbound %s was stored as %d/%s", tag, added.Id, added.Tag)
		}
	}
}
