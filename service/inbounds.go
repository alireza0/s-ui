package service

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// errNoCredentials is returned when enabled clients are assigned to an inbound
// but not one of them holds credentials for its protocol. The user list must
// not simply come out empty in that case: a mixed, socks or http inbound with
// no users accepts everybody without authentication. Such an inbound stays
// out of the core.
var errNoCredentials = common.NewError("no client of the inbound has credentials for its protocol")

type InboundService struct {
	ClientService
}

var (
	missedUsersMu sync.Mutex
	// Ids of the inbounds whose users have changed after the core that runs,
	// or the core that is coming up, loaded them from the database.
	missedUsers = map[uint]struct{}{}
)

func noteMissedUsers(ids []uint) {
	missedUsersMu.Lock()
	defer missedUsersMu.Unlock()
	for _, id := range ids {
		missedUsers[id] = struct{}{}
	}
}

// takeMissedUsers empties the set and hands back the ids that were in it.
func takeMissedUsers() []uint {
	missedUsersMu.Lock()
	defer missedUsersMu.Unlock()
	ids := make([]uint, 0, len(missedUsers))
	for id := range missedUsers {
		ids = append(ids, id)
	}
	clear(missedUsers)
	return ids
}

func (s *InboundService) Get(ids string) (*[]map[string]interface{}, error) {
	if ids == "" {
		return s.GetAll()
	}
	return s.getById(ids)
}

func (s *InboundService) getById(ids string) (*[]map[string]interface{}, error) {
	var inbound []model.Inbound
	var result []map[string]interface{}
	db := database.GetDB()
	err := db.Model(model.Inbound{}).Where("id in ?", strings.Split(ids, ",")).Scan(&inbound).Error
	if err != nil {
		return nil, err
	}
	for _, inb := range inbound {
		inbData, err := inb.MarshalFull()
		if err != nil {
			return nil, err
		}
		result = append(result, *inbData)
	}
	return &result, nil
}

func (s *InboundService) GetAll() (*[]map[string]interface{}, error) {
	db := database.GetDB()
	inbounds := []model.Inbound{}
	err := db.Model(model.Inbound{}).Scan(&inbounds).Error
	if err != nil {
		return nil, err
	}
	var data []map[string]interface{}
	for _, inbound := range inbounds {
		var shadowtls_version uint
		ss_managed := false
		inbData := map[string]interface{}{
			"id":     inbound.Id,
			"type":   inbound.Type,
			"tag":    inbound.Tag,
			"enable": inbound.Enable,
			"tls_id": inbound.TlsId,
		}
		if inbound.Options != nil {
			var restFields map[string]json.RawMessage
			if err := json.Unmarshal(inbound.Options, &restFields); err != nil {
				return nil, err
			}
			inbData["listen"] = restFields["listen"]
			inbData["listen_port"] = restFields["listen_port"]
			if inbound.Type == "shadowtls" {
				json.Unmarshal(restFields["version"], &shadowtls_version)
			}
			if inbound.Type == "shadowsocks" {
				json.Unmarshal(restFields["managed"], &ss_managed)
			}
		}
		if s.hasUser(inbound.Type) &&
			!(inbound.Type == "shadowtls" && shadowtls_version < 3) &&
			!(inbound.Type == "shadowsocks" && ss_managed) {
			users := []string{}
			err = db.Raw("SELECT clients.name FROM clients, json_each(CAST(clients.inbounds AS TEXT)) as je WHERE je.value = ?", inbound.Id).Scan(&users).Error
			if err != nil {
				return nil, err
			}
			inbData["users"] = users
		}

		data = append(data, inbData)
	}
	return &data, nil
}

func (s *InboundService) FromIds(ids []uint) ([]*model.Inbound, error) {
	db := database.GetDB()
	inbounds := []*model.Inbound{}
	err := db.Model(model.Inbound{}).Where("id in ?", ids).Scan(&inbounds).Error
	if err != nil {
		return nil, err
	}
	return inbounds, nil
}

func (s *InboundService) Save(tx *gorm.DB, act string, data json.RawMessage, initUserIds string, hostname string) error {
	var err error

	switch act {
	case "new", "edit":
		var inbound model.Inbound
		err = inbound.UnmarshalJSON(data)
		if err != nil {
			return err
		}
		if inbound.TlsId > 0 {
			// First and not Find: for a deleted pair Find returns no error and an
			// empty pair, and the inbound would be saved and started without TLS
			err = tx.Model(model.Tls{}).Where("id = ?", inbound.TlsId).First(&inbound.Tls).Error
			if err != nil {
				return common.NewErrorf("tls %d: %v", inbound.TlsId, err)
			}
		}
		var oldTag string
		var old model.Inbound
		if act == "edit" {
			// An edit needs its row: tx.Save would insert a deleted inbound again, stripped of its clients
			err = tx.Model(model.Inbound{}).Where("id = ?", inbound.Id).First(&old).Error
			if err != nil {
				return err
			}
			oldTag = old.Tag
			// An edit that says nothing about the switch keeps what is
			// stored: a disabled inbound only comes on when asked to
			if !inbound.EnableSet {
				inbound.Enable = old.Enable
			}
			err = checkRuleSelectors(tx, "inbound", "inbound", oldTag, inbound.Tag)
			if err != nil {
				return err
			}
		}

		err = util.FillOutJson(&inbound, hostname)
		if err != nil {
			return err
		}

		// Create skips a false bool for the column default and reads the
		// default back into the struct, so the flag is kept and set after it
		enable := inbound.Enable
		err = tx.Save(&inbound).Error
		if err != nil {
			return err
		}
		if act == "new" && !enable {
			inbound.Enable = false
			err = tx.Model(model.Inbound{}).Where("id = ?", inbound.Id).Update("enable", false).Error
			if err != nil {
				return err
			}
		}
		switch act {
		case "new":
			err = s.ClientService.UpdateClientsOnInboundAdd(tx, initUserIds, inbound.Id, hostname)
		case "edit":
			err = s.ClientService.UpdateLinksByInboundChange(tx, &[]model.Inbound{inbound}, hostname, oldTag)
		}
		if err != nil {
			return err
		}

		// The core is only called now: a rollback cannot close a listener
		// again, so whatever may refuse the save -- a disabled inbound's tag
		// is taken in the database alone -- has to have refused it by here
		if corePtr.IsRunning() {
			if act == "edit" {
				err = corePtr.RemoveInbound(oldTag)
				if err != nil && err != os.ErrInvalid {
					return err
				}
				// Closing the listener does not end the connections it has
				// accepted. Those were authenticated once, against the stored
				// inbound, and nothing asks them again, so an edit that takes
				// their credentials away has to end them here. A rename does
				// too: sessions carry the tag they arrived under, and every
				// later close searches for the new one.
				if box := corePtr.GetInstance(); box != nil &&
					(!enable || oldTag != inbound.Tag || ownCredentialsChanged(&old, &inbound)) {
					box.SessionTracker().CloseByInbound(oldTag)
				}
			}

			if enable {
				inboundConfig, err := inbound.MarshalJSON()
				if err != nil {
					return err
				}

				if act == "edit" {
					inboundConfig, err = s.addUsers(tx, inboundConfig, inbound.Id, inbound.Type)
				} else {
					inboundConfig, err = s.initUsers(tx, inboundConfig, initUserIds, inbound.Type)
				}
				if err != nil {
					return err
				}

				// An edited inbound with no enabled client left is not put back into the core
				if act == "new" || !s.missingUsers(inbound.Type, inboundConfig) {
					err = corePtr.AddInbound(inboundConfig)
					if err != nil {
						return err
					}
				}
			}
		}
	case "del":
		var tag string
		err = json.Unmarshal(data, &tag)
		if err != nil {
			return err
		}
		if corePtr.IsRunning() {
			err = corePtr.RemoveInbound(tag)
			if err != nil && err != os.ErrInvalid {
				return err
			}
			// Nothing admits the accepted connections any more
			if box := corePtr.GetInstance(); box != nil {
				box.SessionTracker().CloseByInbound(tag)
			}
		}
		var id uint
		err = tx.Model(model.Inbound{}).Select("id").Where("tag = ?", tag).Scan(&id).Error
		if err != nil {
			return err
		}
		err = s.ClientService.UpdateClientsOnInboundDelete(tx, id, tag)
		if err != nil {
			return err
		}
		err = tx.Where("tag = ?", tag).Delete(model.Inbound{}).Error
		if err != nil {
			return err
		}
	default:
		return common.NewErrorf("unknown action: %s", act)
	}
	return nil
}

func (s *InboundService) UpdateOutJsons(tx *gorm.DB, inboundIds []uint, hostname string) error {
	var inbounds []model.Inbound
	err := tx.Model(model.Inbound{}).Preload("Tls").Where("id in ?", inboundIds).Find(&inbounds).Error
	if err != nil {
		return err
	}
	for _, inbound := range inbounds {
		err = util.FillOutJson(&inbound, hostname)
		if err != nil {
			return err
		}
		err = tx.Model(model.Inbound{}).Where("tag = ?", inbound.Tag).Update("out_json", inbound.OutJson).Error
		if err != nil {
			return err
		}
	}

	return nil
}

// GetAllConfig gives the inbounds the core runs, each with at most maxUsers of
// its users, or with all of them when maxUsers is 0.
func (s *InboundService) GetAllConfig(db *gorm.DB, maxUsers int) ([]json.RawMessage, error) {
	var inboundsJson []json.RawMessage
	var inbounds []*model.Inbound
	err := db.Model(model.Inbound{}).Preload("Tls").Where("enable = ?", true).Find(&inbounds).Error
	if err != nil {
		return nil, err
	}
	for _, inbound := range inbounds {
		inboundJson, err := inbound.MarshalJSON()
		if err != nil {
			return nil, err
		}
		inboundJson, err = s.addSomeUsers(db, inboundJson, inbound.Id, inbound.Type, maxUsers)
		if err == errNoCredentials {
			logger.Warning("inbound ", inbound.Tag, " is left out: ", err)
			continue
		}
		if err != nil {
			return nil, err
		}
		if s.missingUsers(inbound.Type, inboundJson) {
			continue
		}
		inboundsJson = append(inboundsJson, inboundJson)
	}
	return inboundsJson, nil
}

// missingUsers tells whether the core is going to reject this inbound for an
// empty user list, which is the case for naive and ShadowTLS v3 once every
// client assigned to them is disabled. Nobody can use such an inbound, so it
// is kept out of the core: passing it on makes the call fail, and makes a
// core start fail for all the other inbounds as well.
func (s *InboundService) missingUsers(inboundType string, inboundJson []byte) bool {
	if inboundType != "naive" && inboundType != "shadowtls" {
		return false
	}
	var inbound struct {
		Tag     string            `json:"tag"`
		Version int               `json:"version"`
		Users   []json.RawMessage `json:"users"`
	}
	if json.Unmarshal(inboundJson, &inbound) != nil || len(inbound.Users) > 0 {
		return false
	}
	if inboundType == "shadowtls" && inbound.Version != 3 {
		return false
	}
	logger.Warning("inbound ", inbound.Tag, " has no enabled client, leaving it out of the core")
	return true
}

func (s *InboundService) hasUser(inboundType string) bool {
	switch inboundType {
	case "mixed", "socks", "http", "shadowsocks", "vmess", "trojan", "naive", "hysteria", "shadowtls", "tuic", "hysteria2", "vless", "anytls", "snell":
		return true
	}
	return false
}

// opensWithoutUsers reports whether the core still admits somebody once the
// inbound's user list is empty. mixed, socks and http stop asking for
// credentials altogether; multi-user shadowsocks 2022 and snell fall back to
// the inbound's own key, which every client's link carries. All other types
// turn everybody away on an empty list.
func (s *InboundService) opensWithoutUsers(inboundType string, inbound map[string]interface{}) bool {
	switch inboundType {
	case "mixed", "socks", "http", "snell":
		return true
	case "shadowsocks":
		method, _ := inbound["method"].(string)
		managed, _ := inbound["managed"].(bool)
		return !managed && (method == "2022-blake3-aes-128-gcm" || method == "2022-blake3-aes-256-gcm")
	}
	return false
}

// lockedUser builds a user that cannot be used to log in: name and secret are
// random and saved nowhere. An inbound holding it goes on demanding
// credentials instead of running without authentication.
func (s *InboundService) lockedUser(inboundType string) json.RawMessage {
	name, secret := common.Random(32), common.Random(32)
	var user map[string]string
	switch inboundType {
	case "shadowsocks":
		// The core expects a 2022 user key in base64
		user = map[string]string{"name": name, "password": base64.StdEncoding.EncodeToString([]byte(secret))}
	case "snell":
		user = map[string]string{"name": name, "userkey": secret}
	default:
		user = map[string]string{"username": name, "password": secret}
	}
	userJson, _ := json.Marshal(user)
	return userJson
}

// ownCredentials lists the options by which an inbound itself decides whom
// to let in, besides or in place of its assigned clients: the shared key of
// a shadowsocks, snell or shadowtls v2 inbound, the destinations of a
// shadowsocks relay, and the version that selects which of these apply.
// Clients are kept up to date by UpdateInboundsUsers; these options change
// in no other way than by saving the inbound.
var ownCredentials = []string{"method", "password", "psk", "destinations", "managed", "version"}

func ownCredentialsChanged(old *model.Inbound, edited *model.Inbound) bool {
	// Reality keys and client certificates belong to the TLS profile
	if old.Type != edited.Type || old.TlsId != edited.TlsId {
		return true
	}
	var oldOptions, newOptions map[string]interface{}
	// Unreadable options cannot be shown to be the same, so they differ
	if json.Unmarshal(old.Options, &oldOptions) != nil || json.Unmarshal(edited.Options, &newOptions) != nil {
		return true
	}
	for _, key := range ownCredentials {
		if !reflect.DeepEqual(oldOptions[key], newOptions[key]) {
			return true
		}
	}
	return false
}

func (s *InboundService) fetchUsers(db *gorm.DB, inboundType string, condition string, args []any, inbound map[string]interface{}, maxUsers int) ([]json.RawMessage, error) {
	if inboundType == "shadowtls" {
		version, _ := inbound["version"].(float64)
		if int(version) < 3 {
			return nil, nil
		}
	}
	configKey := inboundType
	if inboundType == "shadowsocks" {
		method, _ := inbound["method"].(string)
		configKey = util.ShadowsocksClientConfigKey(method)
	}

	var users []string

	// Nothing guarantees that a client assigned to an inbound has an entry for
	// its protocol: the config may predate the protocol or come from an API
	// script, and neither adding an inbound for the client nor a reset that
	// enables it checks one against the other. Such a client is not a user of
	// the inbound. Without the json_type filter its json_extract is NULL, which
	// cannot be scanned into a string, so a single row would break the list for
	// all clients, and with it every user update of the inbound and the start
	// of the core.
	limit := -1 // none, to SQLite
	if maxUsers > 0 {
		limit = maxUsers
	}
	err := db.Raw(
		fmt.Sprintf(`SELECT json_extract(CAST(clients.config AS TEXT), "$.%[1]s")
		FROM clients WHERE enable = true AND %[2]s
		AND json_type(CAST(clients.config AS TEXT), "$.%[1]s") = 'object'
		LIMIT %[3]d`,
			configKey, condition, limit), args...).Scan(&users).Error
	if err != nil {
		return nil, err
	}
	if len(users) == 0 {
		var enabled int64
		err = db.Raw("SELECT COUNT(*) FROM clients WHERE enable = true AND "+condition, args...).Scan(&enabled).Error
		if err != nil {
			return nil, err
		}
		if enabled > 0 {
			return nil, errNoCredentials
		}
	}
	if len(users) == 0 && s.opensWithoutUsers(inboundType, inbound) {
		// The inbound has clients, only none that is enabled right now
		// (disabled, expired or out of quota). Handing the core an empty
		// list would admit them again, and on mixed, socks and http anyone
		// else as well, so it gets a single user that nobody can be.
		var disabled int64
		err = db.Raw(fmt.Sprintf("SELECT COUNT(*) FROM clients WHERE %s", condition), args...).Scan(&disabled).Error
		if err != nil {
			return nil, err
		}
		if disabled > 0 {
			return []json.RawMessage{s.lockedUser(inboundType)}, nil
		}
	}
	stripVision := false
	if inboundType == "vless" {
		transportType := ""
		if tr, ok := inbound["transport"].(map[string]interface{}); ok {
			transportType, _ = tr["type"].(string)
		}
		stripVision = inbound["tls"] == nil || transportType != ""
	}

	var usersJson []json.RawMessage
	for _, user := range users {
		if stripVision {
			user = strings.ReplaceAll(user, "xtls-rprx-vision", "")
		}
		usersJson = append(usersJson, json.RawMessage(user))
	}
	return usersJson, nil
}

func (s *InboundService) addUsers(db *gorm.DB, inboundJson []byte, inboundId uint, inboundType string) ([]byte, error) {
	return s.addSomeUsers(db, inboundJson, inboundId, inboundType, 0)
}

func (s *InboundService) addSomeUsers(db *gorm.DB, inboundJson []byte, inboundId uint, inboundType string, maxUsers int) ([]byte, error) {
	if !s.hasUser(inboundType) {
		return inboundJson, nil
	}

	var inbound map[string]interface{}
	err := json.Unmarshal(inboundJson, &inbound)
	if err != nil {
		return nil, err
	}

	condition := fmt.Sprintf("%d IN (SELECT json_each.value FROM json_each(CAST(clients.inbounds AS TEXT)))", inboundId)
	inbound["users"], err = s.fetchUsers(db, inboundType, condition, nil, inbound, maxUsers)
	if err != nil {
		return nil, err
	}

	return json.Marshal(inbound)
}

func (s *InboundService) initUsers(db *gorm.DB, inboundJson []byte, clientIds string, inboundType string) ([]byte, error) {
	if strings.TrimSpace(clientIds) == "" {
		return inboundJson, nil
	}

	if !s.hasUser(inboundType) {
		return inboundJson, nil
	}

	var inbound map[string]interface{}
	err := json.Unmarshal(inboundJson, &inbound)
	if err != nil {
		return nil, err
	}

	// The ids arrive as a form value, so they are attacker-shaped text, not
	// numbers: splicing them into the SQL condition (id IN (%s)) let a value
	// like "0) OR (1=1" select every enabled client, the same injection
	// class fixed for /api/changes in #1131. Parse each id and pass the
	// numbers as arguments instead, so nothing in the value can change
	// the shape of the query.
	parts := strings.Split(clientIds, ",")
	ids := make([]any, 0, len(parts))
	marks := make([]string, 0, len(parts))
	for _, part := range parts {
		id, err := strconv.ParseUint(strings.TrimSpace(part), 10, 64)
		if err != nil {
			return nil, common.NewError("invalid client id: ", part)
		}
		ids = append(ids, id)
		marks = append(marks, "?")
	}

	condition := "id IN (" + strings.Join(marks, ",") + ")"
	inbound["users"], err = s.fetchUsers(db, inboundType, condition, ids, inbound, 0)
	if err != nil {
		return nil, err
	}

	return json.Marshal(inbound)
}

func (s *InboundService) enabledClientNames(tx *gorm.DB, inboundId uint) (map[string]struct{}, error) {
	var names []string
	err := tx.Raw(
		"SELECT clients.name FROM clients, json_each(CAST(clients.inbounds AS TEXT)) AS je WHERE je.value = ? AND clients.enable = true",
		inboundId).Scan(&names).Error
	if err != nil {
		return nil, err
	}
	keep := make(map[string]struct{}, len(names))
	for _, name := range names {
		keep[name] = struct{}{}
	}
	return keep, nil
}

// lostLastClient reports whether an inbound whose clients were just changed
// has no client assigned any more, enabled or disabled, and is of a type the
// core would keep serving on the resulting empty user list (see
// opensWithoutUsers).
func (s *InboundService) lostLastClient(tx *gorm.DB, inbound *model.Inbound) (bool, error) {
	var options map[string]interface{}
	if len(inbound.Options) > 0 {
		if err := json.Unmarshal(inbound.Options, &options); err != nil {
			return false, err
		}
	}
	if !s.opensWithoutUsers(inbound.Type, options) {
		return false, nil
	}
	var assigned int64
	err := tx.Raw(
		"SELECT COUNT(*) FROM clients, json_each(CAST(clients.inbounds AS TEXT)) AS je WHERE je.value = ?",
		inbound.Id).Scan(&assigned).Error
	return assigned == 0, err
}

// SyncInboundsUsers does the work of UpdateInboundsUsers for callers whose own
// transaction has already committed: the deplete job, the traffic reset job
// and the panel's reset button. Inbounds and users are read and pushed to the
// core while the database write lock is held, like a save. Without the lock a
// save could delete, disable or edit an inbound halfway through, and the update
// restored it in the core from the row read earlier; a deleted inbound has lost
// its clients by then, so an http, socks or mixed one reappeared as an open
// proxy. Stale sessions are closed only once the lock is free again: one whose
// peer has stopped reading takes seconds to close, and saves would queue up.
func (s *InboundService) SyncInboundsUsers(ids []uint) error {
	var closers []func()
	err := database.GetDB().Transaction(func(tx *gorm.DB) (err error) {
		closers, err = s.updateInboundsUsers(tx, ids)
		return err
	})
	for _, closeSessions := range closers {
		closeSessions()
	}
	return err
}

// UpdateInboundsUsers brings the core's user lists of the inbounds in line with
// the database. tx must be a transaction; without one, use SyncInboundsUsers.
func (s *InboundService) UpdateInboundsUsers(tx *gorm.DB, ids []uint) error {
	closers, err := s.updateInboundsUsers(tx, ids)
	for _, closeSessions := range closers {
		closeSessions()
	}
	return err
}

// updateInboundsUsers leaves the sessions it made stale open and hands back
// their closers, even with an error, to be run after the core is updated.
func (s *InboundService) updateInboundsUsers(tx *gorm.DB, ids []uint) ([]func(), error) {
	var inbounds []*model.Inbound
	// A disabled inbound is not in the core, and re-adding it here would turn it back on
	err := tx.Model(model.Inbound{}).Preload("Tls").Where("id in ? AND enable = ?", ids, true).Find(&inbounds).Error
	if err != nil {
		return nil, err
	}
	// Deleting or unassigning the last client of an inbound must not turn it
	// into an open one. Once the client is gone the inbound looks just like one
	// the operator created without clients, so it is disabled: that is visible
	// in the panel, and enabling it again is a deliberate step. The database
	// comes first, so that a core which is down does not start with it later.
	for _, inbound := range inbounds {
		lost, err := s.lostLastClient(tx, inbound)
		if err != nil {
			return nil, err
		}
		if !lost {
			continue
		}
		err = tx.Model(model.Inbound{}).Where("id = ?", inbound.Id).Update("enable", false).Error
		if err != nil {
			return nil, err
		}
		inbound.Enable = false
		logger.Warning("inbound ", inbound.Tag, " has been disabled: no client is assigned to it any more, and with an empty user list it would accept connections it used to refuse")
	}
	// Must stay ahead of the instance lookup. A core in the middle of a start
	// has no instance yet but has loaded its users; startWithUsers replays
	// what is noted here once the instance is published. In this order the
	// lookup below finds that instance or the start finds the note.
	noteMissedUsers(ids)
	// Held for the whole loop below, which interleaves DB queries with core
	// calls. Re-reading the instance after each query would let a restart
	// swap the box mid-loop; a nil here means the core is down or starting.
	box := corePtr.GetInstance()
	if box == nil {
		return nil, nil
	}
	// Every inbound is tried even when one fails. The deplete and reset jobs
	// have already committed the client change and never come back to it, so
	// stopping here would keep disabled clients on the remaining inbounds.
	var errs []error
	var closers []func()
	for _, inbound := range inbounds {
		if !inbound.Enable {
			err = corePtr.RemoveInbound(inbound.Tag)
			if err != nil && err != os.ErrInvalid {
				errs = append(errs, common.NewErrorf("inbound %s: %v", inbound.Tag, err))
				continue
			}
			// The listener is gone, but connections it already accepted are not
			tag := inbound.Tag
			closers = append(closers, func() { box.SessionTracker().CloseByInbound(tag) })
			continue
		}
		closeSessions, err := s.updateInboundUsers(tx, box, inbound)
		if closeSessions != nil {
			closers = append(closers, closeSessions)
		}
		if err != nil {
			errs = append(errs, common.NewErrorf("inbound %s: %v", inbound.Tag, err))
		}
	}
	return closers, errors.Join(errs...)
}

func (s *InboundService) updateInboundUsers(tx *gorm.DB, box *core.Box, inbound *model.Inbound) (func(), error) {
	inboundConfig, err := inbound.MarshalJSON()
	if err != nil {
		return nil, err
	}
	inboundConfig, err = s.addUsers(tx, inboundConfig, inbound.Id, inbound.Type)
	if err == errNoCredentials {
		logger.Warning("inbound ", inbound.Tag, " is taken down: ", err)
		err = corePtr.RemoveInbound(inbound.Tag)
		if err != nil && err != os.ErrInvalid {
			return nil, err
		}
		tag := inbound.Tag
		return func() { box.SessionTracker().CloseByInbound(tag) }, nil
	}
	if err != nil {
		return nil, err
	}

	handled, err := corePtr.UpdateInboundUsers(inboundConfig)
	if err != nil {
		return nil, err
	}
	if handled {
		// Disconnect only users no longer enabled on this inbound
		keep, err := s.enabledClientNames(tx, inbound.Id)
		if err != nil {
			return nil, err
		}
		tag := inbound.Tag
		return func() {
			closed := box.SessionTracker().CloseByInboundUsers(tag, keep)
			cut := corePtr.CloseInboundUserSessions(tag, keep)
			logger.Debug("updated users of inbound ", tag, " in place, closed ", closed, " stale connections and ", cut, " sessions")
		}, nil
	}

	// Fallback: full restart for protocols without in-place user updates
	err = corePtr.RemoveInbound(inbound.Tag)
	if err != nil && err != os.ErrInvalid {
		return nil, err
	}
	tag := inbound.Tag
	closeSessions := func() { box.SessionTracker().CloseByInbound(tag) }
	if s.missingUsers(inbound.Type, inboundConfig) {
		return closeSessions, nil
	}
	return closeSessions, corePtr.AddInbound(inboundConfig)
}

// RestoreInboundsUsers puts the stored users back on the given inbounds. It is
// for a save that handed its own users to the core with UpdateInboundsUsers and
// then did not commit: the database rolls back, the core does not. An inbound
// updated before the one that refused would go on serving a client the panel
// does not list on it, and nothing done to that client later, deleting or
// expiring it included, would reach that inbound. The inbound that refused had
// been removed for its rebuild and is started again here.
func (s *InboundService) RestoreInboundsUsers(ids []uint) {
	if len(ids) == 0 {
		return
	}
	// Only reads, but in a transaction: it takes the write lock a save holds,
	// and so cannot overwrite the users a concurrent save has just pushed.
	err := database.GetDB().Transaction(func(tx *gorm.DB) error {
		// Each inbound on its own, so that one which cannot be restored does
		// not leave those after it with the users of the failed save.
		for _, id := range ids {
			if err := s.UpdateInboundsUsers(tx, []uint{id}); err != nil {
				logger.Error("failed to restore the users of inbound ", id, ": ", err)
			}
		}
		return nil
	})
	if err != nil {
		logger.Error("failed to restore the users of the inbounds: ", err)
	}
}

func (s *InboundService) RestartInbounds(tx *gorm.DB, ids []uint) error {
	box := corePtr.GetInstance()
	if box == nil {
		return nil
	}
	var inbounds []*model.Inbound
	err := tx.Model(model.Inbound{}).Preload("Tls").Where("id in ? AND enable = ?", ids, true).Find(&inbounds).Error
	if err != nil {
		return err
	}
	for _, inbound := range inbounds {
		err = corePtr.RemoveInbound(inbound.Tag)
		if err != nil && err != os.ErrInvalid {
			return err
		}
		// Close all existing connections
		box.SessionTracker().CloseByInbound(inbound.Tag)

		inboundConfig, err := inbound.MarshalJSON()
		if err != nil {
			return err
		}
		inboundConfig, err = s.addUsers(tx, inboundConfig, inbound.Id, inbound.Type)
		if err == errNoCredentials {
			logger.Warning("inbound ", inbound.Tag, " is left out: ", err)
			continue
		}
		if err != nil {
			return err
		}
		if s.missingUsers(inbound.Type, inboundConfig) {
			continue
		}
		err = corePtr.AddInbound(inboundConfig)
		if err != nil {
			return err
		}
	}
	return nil
}
