package service

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

type ClientService struct{}

func (s *ClientService) Get(id string) (*[]model.Client, error) {
	if id == "" {
		return s.GetAll()
	}
	return s.getById(id)
}

func (s *ClientService) getById(id string) (*[]model.Client, error) {
	db := database.GetDB()
	var client []model.Client
	err := db.Model(model.Client{}).Where("id in ?", strings.Split(id, ",")).Scan(&client).Error
	if err != nil {
		return nil, err
	}

	return &client, nil
}

func (s *ClientService) GetAll() (*[]model.Client, error) {
	db := database.GetDB()
	var clients []model.Client
	err := db.Model(model.Client{}).
		Select("`id`, `enable`, `name`, `desc`, `group`, `remark`, `inbounds`, `up`, `down`, `volume`, `expiry`, `created_at`, `online_at`").
		Scan(&clients).Error
	if err != nil {
		return nil, err
	}
	return &clients, nil
}

// validateClientName rejects empty names, globally duplicate names and a
// rename away from a name that a rule's auth_user still selects alone, then
// stores the trimmed name back on the client.
func (s *ClientService) validateClientName(tx *gorm.DB, client *model.Client) error {
	name := strings.TrimSpace(client.Name)
	if name == "" {
		return common.NewError("client name must not be empty")
	}
	query := tx.Model(model.Client{}).Where("name = ?", name)
	if client.Id != 0 {
		query = query.Where("id != ?", client.Id)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return common.NewErrorf("client name %q is already in use", name)
	}
	if client.Id != 0 {
		// The core knows a client's connections by this name: it is their auth_user.
		var oldName string
		err := tx.Model(model.Client{}).Select("name").Where("id = ?", client.Id).Find(&oldName).Error
		if err != nil {
			return err
		}
		if err = checkRuleSelectors(tx, "client", "auth_user", oldName, name); err != nil {
			return err
		}
	}
	client.Name = name
	return nil
}

func (s *ClientService) Save(tx *gorm.DB, act string, data json.RawMessage, hostname string) ([]uint, error) {
	var err error
	var inboundIds []uint

	switch act {
	case "new", "edit":
		var client model.Client
		err = json.Unmarshal(data, &client)
		if err != nil {
			return nil, err
		}
		if err = s.validateClientName(tx, &client); err != nil {
			return nil, err
		}
		if err = setConfigIdentity(&client); err != nil {
			return nil, err
		}
		err = s.updateLinksWithFixedInbounds(tx, []*model.Client{&client}, hostname)
		if err != nil {
			return nil, err
		}
		if act == "edit" {
			// Find changed inbounds
			inboundIds, err = s.findInboundsChanges(tx, &client, false)
			if err != nil {
				return nil, err
			}
			// Preserve managed timestamps (immutable createdAt, stats-managed onlineAt)
			s.preserveServerOwnedFields(tx, &client)
		} else {
			client.CreatedAt = time.Now().Unix()
			err = json.Unmarshal(client.Inbounds, &inboundIds)
			if err != nil {
				return nil, err
			}
		}
		err = tx.Save(&client).Error
		if err != nil {
			return nil, err
		}
	case "addbulk":
		var clients []*model.Client
		err = json.Unmarshal(data, &clients)
		if err != nil {
			return nil, err
		}
		now := time.Now().Unix()
		// Every client is validated before any of them is written, so the
		// batch has to be checked against itself as well as against the table.
		seen := make(map[string]bool, len(clients))
		for _, client := range clients {
			if err = s.validateClientName(tx, client); err != nil {
				return nil, err
			}
			if seen[client.Name] {
				return nil, common.NewErrorf("duplicate client name %q in request", client.Name)
			}
			seen[client.Name] = true
			if err = setConfigIdentity(client); err != nil {
				return nil, err
			}
			client.CreatedAt = now
			var ids []uint
			if err = json.Unmarshal(client.Inbounds, &ids); err != nil {
				return nil, err
			}
			inboundIds = common.UnionUintArray(inboundIds, ids)
		}
		err = s.updateLinksWithFixedInbounds(tx, clients, hostname)
		if err != nil {
			return nil, err
		}
		err = tx.Save(clients).Error
		if err != nil {
			return nil, err
		}
	case "editbulk":
		var clients []*model.Client
		err = json.Unmarshal(data, &clients)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]bool, len(clients))
		for _, client := range clients {
			if err = s.validateClientName(tx, client); err != nil {
				return nil, err
			}
			if seen[client.Name] {
				return nil, common.NewErrorf("duplicate client name %q in request", client.Name)
			}
			seen[client.Name] = true
			changedInboundIds, err := s.findInboundsChanges(tx, client, true)
			if err != nil {
				return nil, err
			}
			if err = setConfigIdentity(client); err != nil {
				return nil, err
			}
			s.preserveServerOwnedFields(tx, client)
			if len(changedInboundIds) > 0 {
				inboundIds = common.UnionUintArray(inboundIds, changedInboundIds)
			}
		}
		if len(inboundIds) > 0 {
			err = s.updateLinksWithFixedInbounds(tx, clients, hostname)
			if err != nil {
				return nil, err
			}
		}
		err = tx.Save(clients).Error
		if err != nil {
			return nil, err
		}
	case "delbulk":
		var ids []uint
		err = json.Unmarshal(data, &ids)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			var client model.Client
			err = tx.Where("id = ?", id).First(&client).Error
			if err != nil {
				return nil, err
			}
			var clientInbounds []uint
			err = json.Unmarshal(client.Inbounds, &clientInbounds)
			if err != nil {
				return nil, err
			}
			inboundIds = common.UnionUintArray(inboundIds, clientInbounds)
		}
		err = tx.Where("id in ?", ids).Delete(model.Client{}).Error
		if err != nil {
			return nil, err
		}
	case "del":
		var id uint
		err = json.Unmarshal(data, &id)
		if err != nil {
			return nil, err
		}
		var client model.Client
		err = tx.Where("id = ?", id).First(&client).Error
		if err != nil {
			return nil, err
		}
		err = json.Unmarshal(client.Inbounds, &inboundIds)
		if err != nil {
			return nil, err
		}
		err = tx.Where("id = ?", id).Delete(model.Client{}).Error
		if err != nil {
			return nil, err
		}
	default:
		return nil, common.NewErrorf("unknown action: %s", act)
	}

	return inboundIds, nil
}

// preserveServerOwnedFields restores the columns the panel maintains itself.
// The traffic counters matter as much as the timestamps: the stats job writes
// up/down every ten seconds, so a stale form would roll them back.
func (s *ClientService) preserveServerOwnedFields(tx *gorm.DB, client *model.Client) {
	var existing model.Client
	if err := tx.Model(model.Client{}).
		Select("created_at", "online_at", "up", "down", "total_up", "total_down").
		Where("id = ?", client.Id).First(&existing).Error; err != nil {
		return
	}
	client.CreatedAt = existing.CreatedAt
	client.OnlineAt = existing.OnlineAt

	if client.Up == 0 && client.Down == 0 {
		client.TotalUp = existing.TotalUp + existing.Up
		client.TotalDown = existing.TotalDown + existing.Down
		return
	}

	client.Up = existing.Up
	client.Down = existing.Down
	client.TotalUp = existing.TotalUp
	client.TotalDown = existing.TotalDown
}

func linkRemark(prefix bool, remark string) string {
	if !prefix {
		return ""
	}
	return remark
}

func clientNameJSON(name string) json.RawMessage {
	encoded, err := json.Marshal(name)
	if err != nil {
		// json.Marshal of a string cannot fail, but never emit broken JSON.
		return json.RawMessage(`""`)
	}
	return json.RawMessage(encoded)
}

func (s *ClientService) updateLinksWithFixedInbounds(tx *gorm.DB, clients []*model.Client, hostname string) error {
	remarkPrefix := (&SettingService{}).SubRemarkPrefix(tx)
	clientInboundIds := make([][]uint, len(clients))
	var allIds []uint
	for i, client := range clients {
		var ids []uint
		if err := json.Unmarshal(client.Inbounds, &ids); err != nil {
			return err
		}
		clientInboundIds[i] = ids
		allIds = common.UnionUintArray(allIds, ids)
	}

	// Zero inbounds means removing local links only
	var inbounds []model.Inbound
	if len(allIds) > 0 {
		err := tx.Model(model.Inbound{}).Preload("Tls").Where("id in ? and type in ?", allIds, util.InboundTypeWithLink).Find(&inbounds).Error
		if err != nil {
			return err
		}
	}
	inboundById := make(map[uint]*model.Inbound, len(inbounds))
	for i := range inbounds {
		inboundById[inbounds[i].Id] = &inbounds[i]
	}

	for index, client := range clients {
		var clientLinks []map[string]string
		if err := json.Unmarshal(client.Links, &clientLinks); err != nil {
			return err
		}

		newClientLinks := []map[string]string{}
		for _, id := range clientInboundIds[index] {
			inbound, ok := inboundById[id]
			if !ok {
				continue
			}
			newLinks := util.LinkGenerator(client.Config, inbound, hostname, linkRemark(remarkPrefix, client.Remark))
			for _, newLink := range newLinks {
				newClientLinks = append(newClientLinks, map[string]string{
					"remark": inbound.Tag,
					"type":   "local",
					"uri":    newLink,
				})
			}
		}

		// Add non local links
		for _, clientLink := range clientLinks {
			if clientLink["type"] != "local" {
				newClientLinks = append(newClientLinks, clientLink)
			}
		}

		links, err := json.MarshalIndent(newClientLinks, "", "  ")
		if err != nil {
			return err
		}
		clients[index].Links = links
	}
	return nil
}

func (s *ClientService) UpdateClientsOnInboundAdd(tx *gorm.DB, initIds string, inboundId uint, hostname string) error {
	remarkPrefix := (&SettingService{}).SubRemarkPrefix(tx)
	clientIds := strings.Split(initIds, ",")
	var clients []model.Client
	err := tx.Model(model.Client{}).Where("id in ?", clientIds).Find(&clients).Error
	if err != nil {
		return err
	}
	var inbound model.Inbound
	err = tx.Model(model.Inbound{}).Preload("Tls").Where("id = ?", inboundId).Find(&inbound).Error
	if err != nil {
		return err
	}
	for _, client := range clients {
		// Add inbounds
		var clientInbounds []uint
		json.Unmarshal(client.Inbounds, &clientInbounds)
		clientInbounds = append(clientInbounds, inboundId)
		client.Inbounds, err = json.MarshalIndent(clientInbounds, "", "  ")
		if err != nil {
			return err
		}
		// Add links
		var clientLinks, newClientLinks []map[string]string
		json.Unmarshal(client.Links, &clientLinks)
		newLinks := util.LinkGenerator(client.Config, &inbound, hostname, linkRemark(remarkPrefix, client.Remark))
		for _, newLink := range newLinks {
			newClientLinks = append(newClientLinks, map[string]string{
				"remark": inbound.Tag,
				"type":   "local",
				"uri":    newLink,
			})
		}
		for _, clientLink := range clientLinks {
			if clientLink["remark"] != inbound.Tag {
				newClientLinks = append(newClientLinks, clientLink)
			}
		}

		client.Links, err = json.MarshalIndent(newClientLinks, "", "  ")
		if err != nil {
			return err
		}
		err = tx.Save(&client).Error
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *ClientService) UpdateClientsOnInboundDelete(tx *gorm.DB, id uint, tag string) error {
	var clientIds []uint
	err := tx.Raw("SELECT clients.id FROM clients, json_each(CAST(clients.inbounds AS TEXT)) AS je WHERE je.value = ?", id).Scan(&clientIds).Error
	if err != nil {
		return err
	}
	if len(clientIds) == 0 {
		return nil
	}
	var clients []model.Client
	err = tx.Model(model.Client{}).Where("id IN ?", clientIds).Find(&clients).Error
	if err != nil {
		return err
	}
	for _, client := range clients {
		// Delete inbounds
		var clientInbounds, newClientInbounds []uint
		json.Unmarshal(client.Inbounds, &clientInbounds)
		for _, clientInbound := range clientInbounds {
			if clientInbound != id {
				newClientInbounds = append(newClientInbounds, clientInbound)
			}
		}
		client.Inbounds, err = json.MarshalIndent(newClientInbounds, "", "  ")
		if err != nil {
			return err
		}
		// Delete links
		var clientLinks, newClientLinks []map[string]string
		json.Unmarshal(client.Links, &clientLinks)
		for _, clientLink := range clientLinks {
			if clientLink["remark"] != tag {
				newClientLinks = append(newClientLinks, clientLink)
			}
		}
		client.Links, err = json.MarshalIndent(newClientLinks, "", "  ")
		if err != nil {
			return err
		}
		err = tx.Save(&client).Error
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *ClientService) UpdateLinksByInboundChange(tx *gorm.DB, inbounds *[]model.Inbound, hostname string, oldTag string) error {
	remarkPrefix := (&SettingService{}).SubRemarkPrefix(tx)
	var err error
	for _, inbound := range *inbounds {
		var clientIds []uint
		err = tx.Raw("SELECT clients.id FROM clients, json_each(CAST(clients.inbounds AS TEXT)) AS je WHERE je.value = ?", inbound.Id).Scan(&clientIds).Error
		if err != nil {
			return err
		}
		if len(clientIds) == 0 {
			continue
		}
		var clients []model.Client
		err = tx.Model(model.Client{}).Where("id IN ?", clientIds).Find(&clients).Error
		if err != nil {
			return err
		}
		for _, client := range clients {
			var clientLinks, newClientLinks []map[string]string
			json.Unmarshal(client.Links, &clientLinks)
			newLinks := util.LinkGenerator(client.Config, &inbound, hostname, linkRemark(remarkPrefix, client.Remark))
			for _, newLink := range newLinks {
				newClientLinks = append(newClientLinks, map[string]string{
					"remark": inbound.Tag,
					"type":   "local",
					"uri":    newLink,
				})
			}
			for _, clientLink := range clientLinks {
				if clientLink["type"] != "local" || (clientLink["remark"] != inbound.Tag && clientLink["remark"] != oldTag) {
					newClientLinks = append(newClientLinks, clientLink)
				}
			}

			client.Links, err = json.MarshalIndent(newClientLinks, "", "  ")
			if err != nil {
				return err
			}
			err = tx.Save(&client).Error
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Rows per statement for the deplete job. SQLite binds at most 32766 variables
// in one statement; at 21 per client and 5 per change these stay far below it,
// so a run with thousands of clients due at once commits instead of failing.
const (
	clientSaveBatch    = 500
	changesInsertBatch = 1000
)

func (s *ClientService) DepleteClients() (inboundIds []uint, err error) {
	var clients []model.Client
	var changes []model.Changes
	var users []string
	changed := false

	dt := time.Now().Unix()
	db := database.GetDB()

	tx := db.Begin()
	defer func() {
		if err == nil {
			// The results carry names so that a failed commit can be returned
			if err = tx.Commit().Error; err != nil {
				inboundIds = nil
				return
			}
			if changed {
				MarkUpdated()
			}
			if err1 := db.Exec("PRAGMA wal_checkpoint(FULL)").Error; err1 != nil {
				logger.Error("Error checkpointing WAL: ", err1.Error())
			}
		} else {
			tx.Rollback()
		}
	}()

	// Reset clients
	inboundIds, changed, err = s.ResetClients(tx, dt)
	if err != nil {
		return nil, err
	}

	// Deplete clients
	err = tx.Model(model.Client{}).Where("enable = true AND ((volume >0 AND up+down > volume) OR (expiry > 0 AND expiry < ?))", dt).Scan(&clients).Error
	if err != nil {
		return nil, err
	}

	for _, client := range clients {
		logger.Debug("Client ", client.Name, " is going to be disabled")
		users = append(users, client.Name)
		var userInbounds []uint
		json.Unmarshal(client.Inbounds, &userInbounds)
		// Find changed inbounds
		inboundIds = common.UnionUintArray(inboundIds, userInbounds)
		changes = append(changes, model.Changes{
			DateTime: dt,
			Actor:    "DepleteJob",
			Key:      "clients",
			Action:   "disable",
			Obj:      clientNameJSON(client.Name),
		})
	}

	// Save changes
	if len(changes) > 0 {
		err = tx.Model(model.Client{}).Where("enable = true AND ((volume >0 AND up+down > volume) OR (expiry > 0 AND expiry < ?))", dt).Update("enable", false).Error
		if err != nil {
			return nil, err
		}
		err = recordChanges(tx, changes...)
		if err != nil {
			return nil, err
		}
		changed = true
	}

	return inboundIds, nil
}

// ResetClients does the resets that are due, and tells whether there were any:
// the caller marks the change once it is committed.
func (s *ClientService) ResetClients(tx *gorm.DB, dt int64) (inboundIds []uint, changed bool, err error) {
	var resetClients, allClients []*model.Client
	var changes []model.Changes
	// Set delay start without periodic reset
	err = tx.Model(model.Client{}).
		Where("enable = true AND delay_start = true AND auto_reset = false AND (Up + Down) > 0").Find(&resetClients).Error
	if err != nil {
		return nil, false, err
	}
	for _, client := range resetClients {
		client.Expiry = dt + (int64(client.ResetDays) * 86400)
		client.DelayStart = false
		changes = append(changes, model.Changes{
			DateTime: dt,
			Actor:    "ResetJob",
			Key:      "clients",
			Action:   "reset",
			Obj:      clientNameJSON(client.Name),
		})
	}
	allClients = append(allClients, resetClients...)

	// Set delay start with periodic reset
	err = tx.Model(model.Client{}).
		Where("enable = true AND delay_start = true AND auto_reset = true AND (Up + Down) > 0").Find(&resetClients).Error
	if err != nil {
		return nil, false, err
	}
	for _, client := range resetClients {
		client.NextReset = dt + (int64(client.ResetDays) * 86400)
		client.DelayStart = false
		changes = append(changes, model.Changes{
			DateTime: dt,
			Actor:    "ResetJob",
			Key:      "clients",
			Action:   "reset",
			Obj:      clientNameJSON(client.Name),
		})
	}
	allClients = append(allClients, resetClients...)

	// reset_days > 0 is a backstop: at zero, NextReset becomes dt + 0 == dt, so
	// the row matches every minute and the volume quota is never reached.
	err = tx.Model(model.Client{}).
		Where("delay_start = false AND auto_reset = true AND reset_days > 0 AND next_reset < ?", dt).Find(&resetClients).Error
	if err != nil {
		return nil, false, err
	}
	for _, client := range resetClients {
		client.NextReset = dt + (int64(client.ResetDays) * 86400)
		// Must be asked while Up and Down still hold the usage of the period.
		reenable := resetReenables(client, dt)
		client.TotalUp += client.Up
		client.TotalDown += client.Down
		client.Up = 0
		client.Down = 0
		changes = append(changes, model.Changes{
			DateTime: dt,
			Actor:    "ResetJob",
			Key:      "clients",
			Action:   "reset",
			Obj:      clientNameJSON(client.Name),
		})
		if reenable {
			client.Enable = true
			var clientInboundIds []uint
			json.Unmarshal(client.Inbounds, &clientInboundIds)
			inboundIds = common.UnionUintArray(inboundIds, clientInboundIds)
		}
	}
	allClients = append(allClients, resetClients...)

	// Save clients
	for chunk := range slices.Chunk(allClients, clientSaveBatch) {
		err = tx.Save(chunk).Error
		if err != nil {
			return nil, false, err
		}
	}

	// Save changes
	if len(changes) > 0 {
		err = recordChanges(tx, changes...)
		if err != nil {
			return nil, false, err
		}
	}
	return inboundIds, len(changes) > 0, nil
}

// resetReenables tells whether resetting a client's traffic should also switch
// it back on. A client can be disabled for three reasons: it used up its
// volume, it passed its expiry, or the operator turned it off. Zeroing the
// counters removes only the first reason, so the answer is yes only for a
// disabled client that is over its volume and has not expired. The limits are
// the ones DepleteClients applies. resetReenablesSQL states the same test for
// a bulk query.
func resetReenables(client *model.Client, dt int64) bool {
	return !client.Enable && client.Volume > 0 && client.Up+client.Down > client.Volume &&
		!(client.Expiry > 0 && client.Expiry < dt)
}

const resetReenablesSQL = "enable = false AND volume > 0 AND up + down > volume AND NOT (expiry > 0 AND expiry < ?)"

// ResetAllClientsTraffic zeroes up/down for every client (accumulating into the
// total counters) and, in the same bulk update, re-enables the clients that
// were disabled because they exceeded their volume. Clients the operator
// turned off and expired clients are left disabled. Used by the global periodic
// traffic reset. Returns the inbounds of the clients it re-enabled, whose users
// the caller updates in the running core.
func (s *ClientService) ResetAllClientsTraffic() ([]uint, error) {
	db := database.GetDB()
	dt := time.Now().Unix()
	var inboundIds []uint
	changed := false

	err := db.Transaction(func(tx *gorm.DB) error {
		var reenabled []model.Client
		if err := tx.Model(model.Client{}).Select("inbounds").Where(resetReenablesSQL, dt).Find(&reenabled).Error; err != nil {
			return err
		}
		for _, client := range reenabled {
			var userInbounds []uint
			json.Unmarshal(client.Inbounds, &userInbounds)
			inboundIds = common.UnionUintArray(inboundIds, userInbounds)
		}

		// Every client to re-enable is over its volume and therefore has
		// traffic, so this condition covers it. The CASE is evaluated against
		// the counters the row held before this statement cleared them.
		result := tx.Model(model.Client{}).
			Where("(up + down) > 0").
			UpdateColumns(map[string]interface{}{
				"total_up":   gorm.Expr("total_up + up"),
				"total_down": gorm.Expr("total_down + down"),
				"up":         0,
				"down":       0,
				"enable":     gorm.Expr("CASE WHEN "+resetReenablesSQL+" THEN true ELSE enable END", dt),
			})
		if result.Error != nil {
			return result.Error
		}

		if result.RowsAffected > 0 {
			if err := recordChanges(tx, model.Changes{
				DateTime: dt,
				Actor:    "ResetTrafficJob",
				Key:      "clients",
				Action:   "reset",
				Obj:      json.RawMessage("\"all\""),
			}); err != nil {
				return err
			}
			changed = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if changed {
		MarkUpdated()
	}
	return inboundIds, nil
}

func setConfigIdentity(client *model.Client) error {
	if client.Name == "" || len(client.Config) < 2 {
		return nil
	}
	var configs map[string]map[string]interface{}
	if err := json.Unmarshal(client.Config, &configs); err != nil {
		return err
	}
	for _, cfg := range configs {
		if _, ok := cfg["name"]; ok {
			cfg["name"] = client.Name
		} else if _, ok := cfg["username"]; ok {
			cfg["username"] = client.Name
		}
	}
	newConfig, err := json.Marshal(configs)
	if err != nil {
		return err
	}
	client.Config = newConfig
	return nil
}

func (s *ClientService) findInboundsChanges(tx *gorm.DB, client *model.Client, fillOmitted bool) ([]uint, error) {
	var err error
	var oldClient model.Client
	var oldInboundIds, newInboundIds []uint
	err = tx.Model(model.Client{}).Where("id = ?", client.Id).First(&oldClient).Error
	if err != nil {
		return nil, err
	}
	if fillOmitted {
		// These are the columns GetAll leaves out of the client list. A bulk edit
		// posts list rows back, so any of them not restored here is saved as zero.
		client.Links = oldClient.Links
		client.Config = oldClient.Config
		client.DelayStart = oldClient.DelayStart
		client.AutoReset = oldClient.AutoReset
		client.ResetDays = oldClient.ResetDays
		client.NextReset = oldClient.NextReset
		// The list also goes stale: zero counters are no reset request here, and
		// an expiry the one-minute job has set since must not be lost. The bulk
		// dialog can move an expiry but not remove one.
		client.Up = oldClient.Up
		client.Down = oldClient.Down
		if client.Expiry == 0 {
			client.Expiry = oldClient.Expiry
		}
	}
	err = json.Unmarshal(oldClient.Inbounds, &oldInboundIds)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(client.Inbounds, &newInboundIds)
	if err != nil {
		return nil, err
	}

	// Check client.Config changes
	if !bytes.Equal(oldClient.Config, client.Config) ||
		oldClient.Name != client.Name ||
		oldClient.Enable != client.Enable {
		return common.UnionUintArray(oldInboundIds, newInboundIds), nil
	}

	// Check client.Inbounds changes
	diffInbounds := common.DiffUintArray(oldInboundIds, newInboundIds)

	return diffInbounds, nil
}
