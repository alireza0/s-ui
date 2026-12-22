package service

import (
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

var (
	LastUpdate int64
	corePtr    *core.Core

	// Serialises whole start/stop/restart/maintenance sequences, not just a
	// flag: corePtr.IsRunning() is false for the seconds a start takes.
	// Outer lock; core.Core.mu is the inner one.
	lifecycleMu sync.Mutex

	failMu            sync.Mutex
	lastStartFailTime time.Time
	startCooldown     = 15 * time.Second
)

type ConfigService struct {
	ClientService
	TlsService
	SettingService
	InboundService
	OutboundService
	ServicesService
	EndpointService
	RouteRuleService
	DnsRuleService
	DnsServerService
}

// SingBoxConfig is the shape GetConfig decodes the stored base config into
// before filling in the objects held in the database. Every top-level sing-box
// key has to be listed here: anything missing is silently dropped on the way
// through, even when the operator wrote it by hand.
type SingBoxConfig struct {
	Schema string          `json:"$schema,omitempty"`
	Log    json.RawMessage `json:"log"`
	Dns    json.RawMessage `json:"dns"`
	Ntp    json.RawMessage `json:"ntp"`
	// Global certificate store settings, and the shared certificate providers
	// referenced by tag from a TLS config's certificate_provider. Providers are
	// edited alongside the TLS configs but stored in the base config.
	Certificate          json.RawMessage   `json:"certificate,omitempty"`
	CertificateProviders []json.RawMessage `json:"certificate_providers,omitempty"`
	// Named HTTP clients, referenced by remote rule-sets and by
	// route.default_http_client.
	HTTPClients       []json.RawMessage `json:"http_clients,omitempty"`
	NetworkNamespaces []json.RawMessage `json:"network_namespaces,omitempty"`
	Inbounds          []json.RawMessage `json:"inbounds"`
	Outbounds         []json.RawMessage `json:"outbounds"`
	Services          []json.RawMessage `json:"services"`
	Endpoints         []json.RawMessage `json:"endpoints"`
	Route             json.RawMessage   `json:"route"`
	Experimental      json.RawMessage   `json:"experimental"`
}

func NewConfigService(core *core.Core) *ConfigService {
	corePtr = core
	return &ConfigService{}
}

// GetConfig builds the whole sing-box config: the base config given, or the
// stored one when data is empty, with the objects the tables hold put in.
func (s *ConfigService) GetConfig(data string) (*[]byte, error) {
	return s.buildConfig(database.GetDB(), data)
}

func (s *ConfigService) buildConfig(db *gorm.DB, data string) (*[]byte, error) {
	var err error
	// With no config stored yet the default one stands in, and it names the
	// default DNS servers: the default rows go with it, whatever the tables
	// hold. Storing the default config puts the same rows in the tables.
	defaultRows := false
	if len(data) == 0 {
		var stored bool
		data, stored, err = storedConfigRow(db)
		if err != nil {
			return nil, err
		}
		defaultRows = !stored
	}
	singboxConfig := SingBoxConfig{}
	err = json.Unmarshal([]byte(data), &singboxConfig)
	if err != nil {
		return nil, err
	}

	singboxConfig.Inbounds, err = s.InboundService.GetAllConfig(db)
	if err != nil {
		return nil, err
	}
	singboxConfig.Outbounds, err = s.OutboundService.GetAllConfig(db)
	if err != nil {
		return nil, err
	}
	singboxConfig.Services, err = s.ServicesService.GetAllConfig(db)
	if err != nil {
		return nil, err
	}
	singboxConfig.Endpoints, err = s.EndpointService.GetAllConfig(db)
	if err != nil {
		return nil, err
	}
	var lists *routingLists
	if defaultRows {
		lists, err = defaultRoutingLists()
	} else {
		lists, err = loadRoutingLists(db)
	}
	if err != nil {
		return nil, err
	}
	if err = lists.apply(&singboxConfig); err != nil {
		return nil, err
	}
	if err = ensureDefaultHTTPClient(&singboxConfig); err != nil {
		return nil, err
	}
	rawConfig, err := json.MarshalIndent(singboxConfig, "", "  ")
	if err != nil {
		return nil, err
	}
	return &rawConfig, nil
}

// defaultHTTPClientTag names the HTTP client remote rule-sets download over
// when the operator has not set one up.
const defaultHTTPClientTag = "default"

// ensureDefaultHTTPClient declares an HTTP client for remote rule-sets that
// name none. Left implicit, sing-box 1.14 downloads them over the default
// outbound and reports that fallback as deprecated; declaring a client with no
// detour says exactly the same thing. It is added to the generated config
// rather than to the stored one, so it also covers rule-sets added later.
//
// An operator who named a default themselves is left alone; one who only
// declared clients still gets a default, since otherwise the rule-sets that
// name none keep falling back.
func ensureDefaultHTTPClient(config *SingBoxConfig) error {
	if len(config.Route) == 0 {
		return nil
	}
	var route map[string]json.RawMessage
	if err := json.Unmarshal(config.Route, &route); err != nil {
		// A route section the panel cannot read is passed through untouched.
		return nil
	}
	if raw, ok := route["default_http_client"]; ok && !isEmptyRawJSON(raw) {
		return nil
	}
	if !hasImplicitHTTPClientRuleSet(route["rule_set"]) {
		return nil
	}

	tagName := unusedHTTPClientTag(config.HTTPClients)
	client, err := json.Marshal(map[string]string{"tag": tagName})
	if err != nil {
		return err
	}
	tag, err := json.Marshal(tagName)
	if err != nil {
		return err
	}
	route["default_http_client"] = tag
	encodedRoute, err := json.Marshal(route)
	if err != nil {
		return err
	}
	config.HTTPClients = append(config.HTTPClients, client)
	config.Route = encodedRoute
	return nil
}

// unusedHTTPClientTag names the added client without colliding with one the
// operator declared.
func unusedHTTPClientTag(clients []json.RawMessage) string {
	taken := make(map[string]struct{}, len(clients))
	for _, client := range clients {
		var fields struct {
			Tag string `json:"tag"`
		}
		if err := json.Unmarshal(client, &fields); err == nil && fields.Tag != "" {
			taken[fields.Tag] = struct{}{}
		}
	}
	tag := defaultHTTPClientTag
	for i := 2; ; i++ {
		if _, exists := taken[tag]; !exists {
			return tag
		}
		tag = defaultHTTPClientTag + "-" + strconv.Itoa(i)
	}
}

// hasImplicitHTTPClientRuleSet reports whether any remote rule-set would fall
// back to the implicit default HTTP client.
func hasImplicitHTTPClientRuleSet(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var ruleSets []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &ruleSets); err != nil {
		return false
	}
	for _, ruleSet := range ruleSets {
		var ruleSetType string
		if err := json.Unmarshal(ruleSet["type"], &ruleSetType); err != nil || ruleSetType != "remote" {
			continue
		}
		if httpClient, ok := ruleSet["http_client"]; !ok || isEmptyRawJSON(httpClient) {
			return true
		}
	}
	return false
}

func isEmptyRawJSON(raw json.RawMessage) bool {
	switch string(raw) {
	case "", "null", `""`, "{}", "[]":
		return true
	}
	return false
}

// inMaintenance reports whether the operator has asked for the core to stay
// stopped. It is checked here rather than at each caller because five different
// paths start the core -- boot, the five-second watchdog, every config save,
// the scheduled traffic reset and a base config change -- and a maintenance
// mode that any one of them could undo would not be one.
func (s *ConfigService) inMaintenance() bool {
	maintenance, err := s.SettingService.GetMaintenance()
	if err != nil {
		logger.Warning("unable to read maintenance setting, assuming off:", err)
		return false
	}
	return maintenance
}

// StartCore starts the core if it is not already running. It does not queue:
// the five-second watchdog calls this, so a caller that finds a sequence in
// flight returns rather than piling up behind it.
func (s *ConfigService) StartCore() error {
	if !lifecycleMu.TryLock() {
		return nil
	}
	defer lifecycleMu.Unlock()
	return s.startCoreLocked(false)
}

// startCoreLocked starts the core. The caller must hold lifecycleMu.
// bypassCooldown is set for operator actions, so a recent failure cannot make
// a button press silently do nothing.
func (s *ConfigService) startCoreLocked(bypassCooldown bool) error {
	// Re-checked under the lock: maintenance can be switched on while this
	// goroutine was waiting.
	if s.inMaintenance() {
		return nil
	}
	if corePtr.IsRunning() {
		return nil
	}
	if !bypassCooldown && coolingDown() {
		logger.Info("start core cooldown ", startCooldown/time.Second, " seconds")
		return nil
	}

	logger.Info("starting core")
	takeMissedUsers() // covered by the GetConfig that follows
	rawConfig, err := s.GetConfig("")
	if err != nil {
		return err
	}
	if err = s.startWithUsers(*rawConfig); err != nil {
		failMu.Lock()
		lastStartFailTime = time.Now()
		failMu.Unlock()
		logger.Error("start sing-box err:", err.Error())
		return err
	}
	// Cleared on success, or one failure arms the cooldown forever.
	failMu.Lock()
	lastStartFailTime = time.Time{}
	failMu.Unlock()
	logger.Info("sing-box started")
	return nil
}

// startWithUsers starts the core, then pushes the users of the inbounds that
// changed between the read of its config and the publication of its instance:
// those changes found no core to go to. The caller must hold lifecycleMu.
func (s *ConfigService) startWithUsers(rawConfig []byte) error {
	if err := corePtr.Start(rawConfig); err != nil {
		return err
	}
	if ids := takeMissedUsers(); len(ids) > 0 {
		if err := s.InboundService.UpdateInboundsUsers(database.GetDB(), ids); err != nil {
			logger.Error("unable to update inbound users after start: ", err)
		}
	}
	return nil
}

// coolingDown reports whether a start failed recently enough that the watchdog
// should hold off.
func coolingDown() bool {
	failMu.Lock()
	defer failMu.Unlock()
	return time.Since(lastStartFailTime) < startCooldown
}

// RestartCore stops and starts the core as one sequence. It blocks rather than
// bailing out like StartCore, so an operator action cannot report success with
// the core left down.
func (s *ConfigService) RestartCore() error {
	// A start that is under way may be waiting on a remote host with no end;
	// the restart replaces it anyway.
	corePtr.CancelStart()
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()

	if s.inMaintenance() {
		return common.NewError("core is stopped for maintenance")
	}
	if err := s.stopCoreLocked(); err != nil {
		return err
	}
	return s.startCoreLocked(true)
}

func (s *ConfigService) restartCoreWithConfig(config json.RawMessage) error {
	if !lifecycleMu.TryLock() {
		// Whatever is starting was given a config older than the one just
		// saved, and may be stuck on a server this save took out. Cancel it;
		// the watchdog brings the core up with the stored config.
		corePtr.CancelStart()
		return nil
	}
	defer lifecycleMu.Unlock()

	if s.inMaintenance() {
		// The config is saved either way; it takes effect when the core is
		// started again.
		return nil
	}

	if corePtr.IsRunning() {
		if err := s.stopCoreLocked(); err != nil {
			logger.Error("restart sing-box err (stop):", err.Error())
			return err
		}
	}
	takeMissedUsers() // covered by the GetConfig that follows
	rawConfig, err := s.GetConfig(string(config))
	if err != nil {
		logger.Error("restart sing-box err (get config):", err.Error())
		return err
	}
	if err := s.startWithUsers(*rawConfig); err != nil {
		logger.Error("restart sing-box err (start):", err.Error())
		return err
	}
	logger.Info("sing-box restarted with new config")
	return nil
}

// SetMaintenance takes the core out of service, or puts it back. The setting is
// written first so the watchdog will not restart what was just stopped, and the
// blocking lock means an in-flight start has finished before we look at
// IsRunning().
func (s *ConfigService) SetMaintenance(enabled bool) error {
	if enabled {
		corePtr.CancelStart()
	}
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()

	if err := s.SettingService.SetMaintenance(enabled); err != nil {
		return err
	}
	if enabled {
		if !corePtr.IsRunning() {
			return nil
		}
		logger.Warning("maintenance mode on: stopping core, clients cannot connect until it is turned off")
		return s.stopCoreLocked()
	}
	logger.Info("maintenance mode off: starting core")
	return s.startCoreLocked(true)
}

// StopCore stops the core. A start that is under way is cancelled first, not
// waited for: the caller is the panel going down or restarting, with its
// servers closed already, and the start keeps the lock for as long as the
// remote server it is fetching from leaves it waiting.
func (s *ConfigService) StopCore() error {
	corePtr.CancelStart()
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	return s.stopCoreLocked()
}

// stopCoreLocked stops the core. The caller must hold lifecycleMu.
func (s *ConfigService) stopCoreLocked() error {
	instance := corePtr.GetInstance()
	err := corePtr.Stop()
	// The instance takes its traffic counters with it, so whatever it counted
	// since the last stats run is saved now. Only after the stop, once its
	// connections are closed, and also when the stop returned an error: the
	// instance is detached in both cases.
	if sErr := (&StatsService{}).saveStoppedStats(instance); sErr != nil {
		logger.Warning("save stats of the stopped core failed: ", sErr)
	}
	if err != nil {
		return err
	}
	logger.Info("sing-box stopped")
	return nil
}

func (s *ConfigService) CheckOutbound(tag string, link string) core.CheckOutboundResult {
	if tag == "" {
		return core.CheckOutboundResult{Error: "missing query parameter: tag"}
	}
	if corePtr == nil {
		return core.CheckOutboundResult{Error: "core not running"}
	}
	return corePtr.CheckOutbound(tag, link)
}

// Save applies one object's change. configBase is the ConfigStamp of the config
// the caller's page was loaded with; a config save from a stale page is refused.
func (s *ConfigService) Save(obj string, act string, data json.RawMessage, initUsers string, loginUser string, hostname string, configBase string) (saved []string, err error) {
	var objs []string = []string{obj}
	// Set when the config object changed, or when the edited endpoint is one
	// the route holds. The restart waits for the commit, or a later rollback
	// leaves the core running a config that was never saved.
	var restartWith json.RawMessage
	// Ids of the inbounds that were given new users inside the transaction.
	// A rollback does not reach the core, so when the save does not commit
	// they have to be set back to the users that are stored.
	var pushedUsers []uint
	// Set once the running core routes by what this save stored.
	var routingApplied bool
	// The inbounds whose users this save changed, and the core instance that
	// was there to receive them when the save began (nil if none was).
	var inboundIds []uint
	box := corePtr.GetInstance()

	db := database.GetDB()
	tx := db.Begin()
	defer func() {
		// A panic leaves err nil, which would otherwise commit a half-applied
		// transaction while gin tells the operator the save failed.
		if r := recover(); r != nil {
			tx.Rollback()
			s.InboundService.RestoreInboundsUsers(pushedUsers)
			panic(r)
		}
		if err != nil {
			tx.Rollback()
			s.InboundService.RestoreInboundsUsers(pushedUsers)
			if routingApplied {
				s.revertCore(obj, nil)
			}
			return
		}
		if cErr := tx.Commit().Error; cErr != nil {
			logger.Error("failed to commit config save: ", cErr)
			s.InboundService.RestoreInboundsUsers(pushedUsers)
			// This is why the results carry names: the database holds none
			// of it, and the caller has to hear that instead of a success.
			saved, err = nil, common.NewErrorf("failed to commit: %v", cErr)
			// The users were put back above; any other change reached the
			// core before the commit and needs it started again.
			s.revertCore(obj, nil)
			return
		}
		// The push in the transaction reached no core, or one replaced since,
		// and a core that was starting may have loaded the pre-commit users.
		if len(inboundIds) > 0 && (box == nil || box != corePtr.GetInstance()) {
			if uErr := s.InboundService.SyncInboundsUsers(inboundIds); uErr != nil {
				logger.Error("unable to update inbound users: ", uErr)
			}
		}
		if restartWith != nil {
			// Detached: a restart takes seconds and this is an HTTP handler.
			// The recover is required -- a panic here is outside gin's reach.
			go func() {
				defer func() {
					if r := recover(); r != nil {
						logger.Error("panic while restarting core with new config: ", r)
					}
				}()
				_ = s.restartCoreWithConfig(restartWith)
			}()
			return
		}
		// Try to start core if it is not running
		if !corePtr.IsRunning() {
			s.StartCore()
		}
	}()

	switch obj {
	case "clients":
		inboundIds, err = s.ClientService.Save(tx, act, data, hostname)
		if err == nil && len(inboundIds) > 0 {
			objs = append(objs, "inbounds")
			pushedUsers = inboundIds
			err = s.InboundService.UpdateInboundsUsers(tx, inboundIds)
			if err != nil {
				return nil, common.NewErrorf("failed to update users for inbounds: %v", err)
			}
		}
	case "tls":
		err = s.TlsService.Save(tx, act, data, hostname)
		objs = append(objs, "clients", "inbounds")
	case "inbounds":
		err = s.InboundService.Save(tx, act, data, initUsers, hostname)
		objs = append(objs, "clients")
	case "outbounds":
		err = s.OutboundService.Save(tx, act, data)
	case "services":
		err = s.ServicesService.Save(tx, act, data)
	case "endpoints":
		held := false
		if act == "edit" {
			held, err = s.EndpointService.heldByRoute(tx, data)
			if err != nil {
				return nil, err
			}
		}
		err = s.EndpointService.Save(tx, act, data)
		if err == nil && held {
			// The running core was not given this edit. An empty config
			// means the stored one: the core starts again with that.
			restartWith = json.RawMessage{}
		}
	case "rules", "dnsrules", "dnsservers":
		var base string
		if base, err = storedConfig(tx); err != nil {
			return nil, err
		}
		switch {
		case obj == "rules" && act == "import":
			err = s.RouteRuleService.Import(tx, data)
			objs = append(objs, "config")
		case obj == "rules":
			err = s.RouteRuleService.Save(tx, act, data)
		case obj == "dnsrules":
			err = s.DnsRuleService.Save(tx, act, data)
		default:
			err = s.DnsServerService.Save(tx, act, data)
		}
		if err != nil {
			return nil, err
		}
		var restart bool
		restart, err = s.applyRouting(tx, base, true)
		routingApplied = err == nil && !restart
		if restart {
			restartWith = json.RawMessage{}
		}
	case "config":
		if err = s.SettingService.checkConfigBase(tx, configBase); err != nil {
			return nil, err
		}
		if err = checkBaseConfigLists(data); err != nil {
			return nil, err
		}
		var base string
		if base, err = storedConfig(tx); err != nil {
			return nil, err
		}
		err = s.SettingService.SaveConfig(tx, data)
		if err != nil {
			return nil, err
		}
		var restart bool
		restart, err = s.applyRouting(tx, base, false)
		routingApplied = err == nil && !restart
		if restart {
			configData := make(json.RawMessage, len(data))
			copy(configData, data)
			restartWith = configData
		}
	case "settings":
		remarkPrefix := s.SettingService.SubRemarkPrefix(tx)
		err = s.SettingService.Save(tx, data)
		// Stored client links carry the remark prefix, so flipping it has to
		// rebuild them, the way a TLS edit does.
		if err == nil && s.SettingService.SubRemarkPrefix(tx) != remarkPrefix {
			var inbounds []model.Inbound
			err = tx.Model(model.Inbound{}).Preload("Tls").Find(&inbounds).Error
			if err == nil {
				err = s.ClientService.UpdateLinksByInboundChange(tx, &inbounds, hostname, "")
				objs = append(objs, "clients")
			}
		}
	default:
		return nil, common.NewError("unknown object: ", obj)
	}
	if err != nil {
		return nil, err
	}

	dt := time.Now().Unix()
	err = recordChanges(tx, model.Changes{
		DateTime: dt,
		Actor:    loginUser,
		Key:      obj,
		Action:   act,
		Obj:      data,
	})
	if err != nil {
		return nil, err
	}

	LastUpdate = time.Now().Unix()

	return objs, nil
}

// applyRouting brings a running core in line with a save, made in tx, that
// changed the base config from base, and the routing tables when tables is
// set. When nothing but what a routing reload replaces was changed -- the route
// rules, the rule-sets, the DNS section -- the core gets the new routing in
// place, before the commit, so that what it cannot load is refused. Otherwise
// restart says the core has to be started again with the stored config once
// the save is committed.
func (s *ConfigService) applyRouting(tx *gorm.DB, base string, tables bool) (restart bool, err error) {
	if !corePtr.IsRunning() {
		// Saved either way: the start that follows the commit loads it.
		return false, nil
	}
	newBase, err := storedConfig(tx)
	if err != nil {
		return false, err
	}
	if !tables && newBase == base {
		return false, nil
	}
	if !routingOnlyChange(base, newBase) {
		return true, nil
	}
	err = s.reloadRouting(tx)
	if errors.Is(err, core.ErrRestartNeeded) {
		return true, nil
	}
	if err != nil && !corePtr.IsRunning() {
		// The core stopped meanwhile; the start after the commit loads it.
		return false, nil
	}
	return false, err
}

// reloadRouting gives the running core the routing stored in db.
func (s *ConfigService) reloadRouting(db *gorm.DB) error {
	if !corePtr.IsRunning() {
		return nil
	}
	rawConfig, err := s.buildConfig(db, "")
	if err != nil {
		return err
	}
	err = corePtr.ReloadRouting(*rawConfig)
	if errors.Is(err, core.ErrRestartNeeded) {
		return err
	}
	if err != nil {
		return common.NewErrorf("the core cannot load this: %v", err)
	}
	return nil
}

// routingOnlyChange tells whether two base configs differ in nothing but the
// parts a routing reload replaces. Each is compared as GetConfig hands it to
// the core: a remote rule-set that names no HTTP client makes it declare one,
// and the HTTP clients are not among those parts.
func routingOnlyChange(before string, after string) bool {
	a, errA := nonRoutingPart(before)
	b, errB := nonRoutingPart(after)
	return errA == nil && errB == nil && a == b
}

func nonRoutingPart(base string) (string, error) {
	var config SingBoxConfig
	if err := json.Unmarshal([]byte(base), &config); err != nil {
		return "", err
	}
	if err := ensureDefaultHTTPClient(&config); err != nil {
		return "", err
	}
	raw, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	var generic map[string]any
	if err = json.Unmarshal(raw, &generic); err != nil {
		return "", err
	}
	delete(generic, "dns")
	if route, ok := generic["route"].(map[string]any); ok {
		delete(route, "rules")
		delete(route, "rule_set")
	}
	// A map is written with its keys in order, at every depth.
	canonical, err := json.Marshal(generic)
	return string(canonical), err
}

// revertCore brings the running core back in line with the database when a
// save that the core had already been given could not be committed. Left
// alone, the core would go on with a change the operator was just told is not
// saved, and the next update read from the database would silently undo it.
// Users can be swapped in place, the way the deplete job does it; every other
// kind has no in-place undo and needs the core started again. The config
// object is absent: its restart only happens once the commit went through.
func (s *ConfigService) revertCore(obj string, inboundIds []uint) {
	if !corePtr.IsRunning() {
		return
	}
	var err error
	switch obj {
	case "clients":
		if len(inboundIds) > 0 {
			err = s.InboundService.UpdateInboundsUsers(database.GetDB(), inboundIds)
		}
	case "tls", "inbounds", "outbounds", "services", "endpoints":
		err = s.RestartCore()
	case "rules", "dnsrules", "dnsservers", "config":
		// The routing the core was given goes back to what is stored.
		if err = s.reloadRouting(database.GetDB()); err != nil {
			err = s.RestartCore()
		}
	}
	if err != nil {
		logger.Error("failed to revert core after a failed commit: ", err)
	}
}

func (s *ConfigService) CheckChanges(lu string) (bool, error) {
	if lu == "" {
		return true, nil
	}
	intLu, err := strconv.ParseInt(lu, 10, 64)
	if err != nil {
		return false, err
	}
	if LastUpdate == 0 {
		// The first poll since this process started. Its page was loaded from
		// an earlier process, whose data may since have been replaced -- by a
		// restore, say, whose changes log says nothing newer than the page
		// (#1374) -- so every page reloads once.
		LastUpdate = time.Now().Unix()
		return true, nil
	}
	return LastUpdate > intLu, nil
}

func (s *ConfigService) GetChanges(actor string, chngKey string, count string) []model.Changes {
	c, _ := strconv.Atoi(count)
	db := database.GetDB()
	tx := db.Model(model.Changes{}).Where("`id` > 0")
	if len(actor) > 0 {
		tx = tx.Where("`actor` = ?", actor)
	}
	if len(chngKey) > 0 {
		tx = tx.Where("`key` = ?", chngKey)
	}
	var chngs []model.Changes
	err := tx.Order("`id` desc").Limit(c).Scan(&chngs).Error
	if err != nil {
		logger.Warning(err)
	}
	return chngs
}
