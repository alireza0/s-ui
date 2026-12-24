package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

var (
	corePtr *core.Core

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

// GetConfig builds the whole sing-box config: the stored base config with the
// objects the tables hold put in.
func (s *ConfigService) GetConfig() (*[]byte, error) {
	db := database.GetDB()
	routing, err := loadRouting(db)
	if err != nil {
		return nil, err
	}
	return s.buildConfig(db, routing, 0)
}

// buildConfig puts the objects stored in db into the base config and the lists
// of routing. With maxUsers it gives each inbound no more users than that. One
// is enough to tell whether the core can build the config, and to build it
// with thousands takes seconds.
func (s *ConfigService) buildConfig(db *gorm.DB, routing *storedRouting, maxUsers int) (*[]byte, error) {
	singboxConfig := SingBoxConfig{}
	err := json.Unmarshal([]byte(routing.base), &singboxConfig)
	if err != nil {
		return nil, err
	}

	singboxConfig.Inbounds, err = s.InboundService.GetAllConfig(db, maxUsers)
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
	if err = routing.lists.apply(&singboxConfig); err != nil {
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
	rawConfig, err := s.GetConfig()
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

// restartPending is set while a restartWithStored waits for its turn.
var restartPending atomic.Bool

// detached counts the restarts and reloads that outlive the save they follow,
// so that a test can wait for them before the next one swaps the database.
var detached sync.WaitGroup

// restartWithStored restarts the core with the config a save has just stored.
// It waits for a start or stop that is under way, so it is not for a caller
// that somebody waits on.
func (s *ConfigService) restartWithStored() error {
	if !restartPending.CompareAndSwap(false, true) {
		// The one that waits reads the config when its turn comes, this save
		// included.
		return nil
	}
	for !lifecycleMu.TryLock() {
		// Whatever is starting was given a config older than the one just
		// saved, and may be stuck on a server this save took out. It is
		// cancelled until it gives up: a start that is still building its
		// box cannot be yet.
		corePtr.CancelStart()
		time.Sleep(50 * time.Millisecond)
	}
	defer lifecycleMu.Unlock()
	restartPending.Store(false)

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
	rawConfig, err := s.GetConfig()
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
	// Set when the core has to be started again with what this save stores. The
	// restart waits for the commit, or a later rollback leaves the core running
	// a config that was never saved.
	restart := false
	// Ids of the inbounds that were given new users inside the transaction.
	// A rollback does not reach the core, so when the save does not commit
	// they have to be set back to the users that are stored.
	var pushedUsers []uint
	// The inbounds whose users this save changed, and the core instance that
	// was there to receive them when the save began (nil if none was).
	var inboundIds []uint
	box := corePtr.GetInstance()
	// The routing this save leads to, up and waiting beside the one in use.
	var plan routingPlan
	if isRoutingObject(obj) {
		// Held to the end of the save: what was prepared has to be what is
		// stored, and what is stored last what the core ends up with.
		routingMu.Lock()
		defer routingMu.Unlock()
		// After a reset of the settings the defaults stand in for a config
		// that is not stored. They are stored before something is added to
		// them, or storing them later would take that away again.
		if err = s.SettingService.ensureConfig(); err != nil {
			return nil, err
		}
		if plan, err = s.planRouting(obj, act, data, configBase); err != nil {
			return nil, err
		}
	}

	// Set when the routing of the running core has to be built again with what
	// this save stores.
	reload := false
	if act == "edit" && (obj == "outbounds" || obj == "endpoints") {
		if err = s.checkEdit(obj, data); err != nil {
			return nil, err
		}
	}

	db := database.GetDB()
	tx := db.Begin()
	defer func() {
		committed := false
		defer func() {
			if plan.prepared != nil && !committed {
				plan.prepared.Discard()
			}
		}()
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
		committed = true
		MarkUpdated()
		if plan.prepared != nil && !plan.prepared.Apply() {
			// The core it was prepared for is gone, and the one that took its
			// place may have been given the config from before the commit.
			restart = true
		}
		// The push in the transaction reached no core, or one replaced since,
		// and a core that was starting may have loaded the pre-commit users.
		if len(inboundIds) > 0 && (box == nil || box != corePtr.GetInstance()) {
			if uErr := s.InboundService.SyncInboundsUsers(inboundIds); uErr != nil {
				logger.Error("unable to update inbound users: ", uErr)
			}
		}
		if restart || reload && corePtr.IsRunning() {
			// Detached: a restart takes seconds and this is an HTTP handler.
			// The recover is required -- a panic here is outside gin's reach.
			detached.Go(func() {
				defer func() {
					if r := recover(); r != nil {
						logger.Error("panic while giving the core its new config: ", r)
					}
				}()
				if restart {
					_ = s.restartWithStored()
				} else {
					s.reloadWithStored()
				}
			})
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
		var use tagUse
		if act == "edit" {
			if _, use, err = useOfEdited(tx, model.Outbound{}, data); err != nil {
				return nil, err
			}
		}
		err = s.OutboundService.Save(tx, act, data)
		reload, restart = use.routing, use.box
	case "services":
		if act == "edit" {
			if restart, err = editedServiceIsHeld(tx, data); err != nil {
				return nil, err
			}
		}
		err = s.ServicesService.Save(tx, act, data)
	case "endpoints":
		var use tagUse
		if act == "edit" {
			if _, use, err = useOfEdited(tx, model.Endpoint{}, data); err != nil {
				return nil, err
			}
		}
		err = s.EndpointService.Save(tx, act, data)
		// The running core is not given the edit of an endpoint that is held.
		reload, restart = use.routing, use.held
	case "rules", "dnsrules", "dnsservers", "config":
		if objs, err = s.saveRouting(tx, obj, act, data, configBase); err != nil {
			return nil, err
		}
		if err = s.confirmPlan(tx, plan); err != nil {
			return nil, err
		}
		restart = plan.restart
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

	return objs, nil
}

// routingMu keeps the saves that change the routing apart. They prepare their
// routing before they open the transaction that stores it.
var routingMu sync.Mutex

func isRoutingObject(obj string) bool {
	switch obj {
	case "rules", "dnsrules", "dnsservers", "config":
		return true
	}
	return false
}

// saveRouting stores a change of a routing object in tx, and names the objects
// the caller has to load again.
func (s *ConfigService) saveRouting(tx *gorm.DB, obj string, act string, data json.RawMessage, configBase string) ([]string, error) {
	switch {
	case obj == "rules" && act == "import":
		return []string{obj, "config"}, s.RouteRuleService.Import(tx, data)
	case obj == "rules":
		return []string{obj}, s.RouteRuleService.Save(tx, act, data)
	case obj == "dnsrules":
		return []string{obj}, s.DnsRuleService.Save(tx, act, data)
	case obj == "dnsservers":
		return []string{obj}, s.DnsServerService.Save(tx, act, data)
	}
	if err := s.SettingService.checkConfigBase(tx, configBase); err != nil {
		return nil, err
	}
	if err := checkBaseConfigLists(data); err != nil {
		return nil, err
	}
	return []string{obj}, s.SettingService.SaveConfig(tx, data)
}

// routingPlan is how a save of a routing object reaches the core once it is
// committed. With neither restart nor prepared set the core has nothing to be
// told.
type routingPlan struct {
	// restart starts the core again with the stored config
	restart bool
	// prepared is applied to the running core
	prepared *core.PreparedRouting
	// before and after are the routing without the save and with it, objects
	// what else the config was made of when it was checked.
	before, after *storedRouting
	objects       savedObjects
}

// planRouting tries the save out in a transaction it rolls back, checks that
// the core can start with the outcome, and when the change is one the running
// core can take in place -- the route rules, the rule-sets, the DNS section --
// prepares the new routing. All that is done here, ahead of the transaction
// that counts: a rule-set may have to be downloaded, or read from a file of a
// million lines. SQLite has one writer, and every other save and the traffic
// accounting would wait for it.
func (s *ConfigService) planRouting(obj string, act string, data json.RawMessage, configBase string) (routingPlan, error) {
	var plan routingPlan
	err := func() (err error) {
		tx := database.GetDB().Begin()
		if tx.Error != nil {
			return tx.Error
		}
		defer tx.Rollback()
		if plan.before, err = loadRouting(tx); err != nil {
			return err
		}
		if _, err = s.saveRouting(tx, obj, act, data, configBase); err != nil {
			return err
		}
		plan.after, err = loadRouting(tx)
		return err
	}()
	if err != nil {
		return routingPlan{}, err
	}
	changed := !plan.before.equal(plan.after)
	running := corePtr.IsRunning()
	if running && !changed {
		// Only a name, say.
		return plan, nil
	}
	db := database.GetDB()
	// Read ahead of the config: a change that comes in between is noticed.
	if plan.objects, err = s.loadObjects(db); err != nil {
		return routingPlan{}, err
	}
	rawConfig, err := s.checkStart(db, plan)
	if err != nil {
		return routingPlan{}, err
	}
	if !running {
		// A start may be under way, with the config from before this save. The
		// restart ends it, and does nothing while the core is held stopped.
		plan.restart = true
		return plan, nil
	}
	plan.prepared, err = corePtr.PrepareRouting(rawConfig)
	if errors.Is(err, core.ErrRestartNeeded) || err != nil && !corePtr.IsRunning() {
		plan.restart = true
		return plan, nil
	}
	if err != nil {
		return routingPlan{}, common.NewErrorf("the core cannot load this: %v", plan.after.lists.nameRules(err))
	}
	if !routingOnlyChange(plan.before.base, plan.after.base) {
		// The rest needs a restart. The routing was only tried out, so that it
		// is not the restart that finds out it does not work.
		plan.prepared.Discard()
		plan.prepared, plan.restart = nil, true
	}
	return plan, nil
}

// checkStart refuses a plan the core could not start with. The routing in use
// says nothing about the rest: an inbound, an endpoint or a service may need a
// DNS server or a rule-set this save takes away, and the core would only find
// out at its next start, whenever that is. It returns the config it checked,
// which has one user per inbound.
func (s *ConfigService) checkStart(db *gorm.DB, plan routingPlan) ([]byte, error) {
	rawConfig, err := s.buildConfig(db, plan.after, 1)
	if err != nil {
		return nil, err
	}
	return *rawConfig, checkStartable(*rawConfig, plan.after.lists, func() (*[]byte, error) { return s.buildConfig(db, plan.before, 1) })
}

// checkStartable refuses a config the core could not start with. What was wrong
// before the save already is let through: a config with more than one fault has
// to be mended one save at a time. lists are those rawConfig was built with.
func checkStartable(rawConfig []byte, lists *routingLists, before func() (*[]byte, error)) error {
	err := corePtr.CheckConfig(rawConfig)
	if err == nil {
		return nil
	}
	rawBefore, bErr := before()
	if bErr != nil {
		return bErr
	}
	if added := core.NewError(corePtr.CheckConfig(*rawBefore), err); added != nil {
		return common.NewErrorf("the core cannot start with this: %v", lists.nameRules(added))
	}
	logger.Warning("the stored config has a fault: ", lists.nameRules(err))
	return nil
}

// checkEdit refuses an edit of an outbound or an endpoint that the core could
// not start with, say because a DNS server cannot dial through what the
// outbound is about to become. Only one that something looks up at the start is
// checked. Like planRouting it keeps out of the transaction that counts.
func (s *ConfigService) checkEdit(obj string, data json.RawMessage) error {
	var edited []byte
	var table any
	var newTag string
	var err error
	if obj == "outbounds" {
		var outbound model.Outbound
		if err = outbound.UnmarshalJSON(data); err == nil {
			err = checkServerPorts(outbound.Options)
		}
		if err == nil {
			edited, err = outbound.MarshalJSON()
		}
		table, newTag = model.Outbound{}, outbound.Tag
	} else {
		var endpoint model.Endpoint
		if err = endpoint.UnmarshalJSON(data); err == nil {
			edited, err = endpoint.MarshalJSON()
		}
		table, newTag = model.Endpoint{}, endpoint.Tag
	}
	if err != nil {
		return err
	}
	db := database.GetDB()
	tag, use, err := useOfEdited(db, table, data)
	if err != nil || tag != newTag || !use.routing && !use.held {
		// The save itself refuses to rename something that is in use.
		return err
	}
	routing, err := loadRouting(db)
	if err != nil {
		return err
	}
	before, err := s.buildConfig(db, routing, 1)
	if err != nil {
		return err
	}
	after, err := replaceTagged(*before, obj, tag, edited)
	if err != nil {
		return err
	}
	return checkStartable(after, routing.lists, func() (*[]byte, error) { return before, nil })
}

// replaceTagged puts item in the place of the one with the tag in a list of the
// config.
func replaceTagged(rawConfig []byte, list string, tag string, item []byte) ([]byte, error) {
	var config map[string]json.RawMessage
	if err := json.Unmarshal(rawConfig, &config); err != nil {
		return nil, err
	}
	var items []json.RawMessage
	if err := json.Unmarshal(config[list], &items); err != nil {
		return nil, err
	}
	for i := range items {
		var named struct {
			Tag string `json:"tag"`
		}
		if json.Unmarshal(items[i], &named) == nil && named.Tag == tag {
			items[i] = item
		}
	}
	replaced, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	config[list] = replaced
	return json.Marshal(config)
}

// reloadWithStored has the running core build its routing again from what is
// stored.
func (s *ConfigService) reloadWithStored() {
	err := func() error {
		routingMu.Lock()
		defer routingMu.Unlock()
		if !corePtr.IsRunning() {
			return nil
		}
		db := database.GetDB()
		routing, err := loadRouting(db)
		if err != nil {
			return err
		}
		rawConfig, err := s.buildConfig(db, routing, 1)
		if err != nil {
			return err
		}
		prepared, err := corePtr.PrepareRouting(*rawConfig)
		if err != nil {
			return err
		}
		if !prepared.Apply() {
			// The core was stopped meanwhile. The one that follows may have been
			// given the config from before the save.
			return core.ErrRestartNeeded
		}
		return nil
	}()
	if errors.Is(err, core.ErrRestartNeeded) {
		err = s.restartWithStored()
	}
	if err != nil {
		logger.Error("reload the routing after an edit: ", err)
	}
}

// errSavedMeanwhile refuses a save that was checked against something another
// save has changed since.
var errSavedMeanwhile = errors.New("something this change depends on was saved at the same moment: save it again")

// confirmPlan makes sure, in the transaction of the save, that the plan was
// made from what the save ends up with.
func (s *ConfigService) confirmPlan(tx *gorm.DB, plan routingPlan) error {
	after, err := loadRouting(tx)
	if err != nil {
		return err
	}
	if !after.equal(plan.after) {
		return errSavedMeanwhile
	}
	if !plan.restart && plan.prepared == nil {
		return nil
	}
	objects, err := s.loadObjects(tx)
	if err != nil {
		return err
	}
	if plan.prepared != nil && objects.dialled != plan.objects.dialled {
		// A preferred_by rule holds the endpoint it names from the moment it
		// starts, and this one started with the endpoint from before.
		return errSavedMeanwhile
	}
	if objects != plan.objects {
		_, err = s.checkStart(tx, plan)
	}
	return err
}

// storedRouting is what the routing objects hold: the base config and the
// lists that go into it.
type storedRouting struct {
	base  string
	lists *routingLists
}

func loadRouting(db *gorm.DB) (*storedRouting, error) {
	base, stored, err := storedConfigRow(db)
	if err != nil {
		return nil, err
	}
	routing := &storedRouting{base: base}
	if stored {
		routing.lists, err = loadRoutingLists(db)
	} else {
		// With no config stored yet the default one stands in, and it names
		// the default DNS servers: the default rows go with it, whatever the
		// tables hold. Storing the default config puts the same rows in them.
		routing.lists, err = defaultRoutingLists()
	}
	return routing, err
}

func (r *storedRouting) equal(other *storedRouting) bool {
	same := func(a, b []json.RawMessage) bool {
		return slices.EqualFunc(a, b, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) })
	}
	return r.base == other.base && same(r.lists.dnsServers, other.lists.dnsServers) &&
		same(r.lists.dnsRules, other.lists.dnsRules) && same(r.lists.routeRules, other.lists.routeRules)
}

// savedObjects is what a config is made of besides the routing, in a form that
// can be compared. The users of the inbounds are not in it.
type savedObjects struct {
	dialled string // outbounds and endpoints
	served  string // inbounds and services
}

func (s *ConfigService) loadObjects(db *gorm.DB) (savedObjects, error) {
	outbounds, err := s.OutboundService.GetAllConfig(db)
	if err != nil {
		return savedObjects{}, err
	}
	endpoints, err := s.EndpointService.GetAllConfig(db)
	if err != nil {
		return savedObjects{}, err
	}
	services, err := s.ServicesService.GetAllConfig(db)
	if err != nil {
		return savedObjects{}, err
	}
	var inbounds []model.Inbound
	if err = db.Preload("Tls").Where("enable = ?", true).Find(&inbounds).Error; err != nil {
		return savedObjects{}, err
	}
	dialled, err := json.Marshal([][]json.RawMessage{outbounds, endpoints})
	if err != nil {
		return savedObjects{}, err
	}
	served, err := json.Marshal(map[string]any{"inbounds": inbounds, "services": services})
	return savedObjects{dialled: string(dialled), served: string(served)}, err
}

// routingOnlyChange tells whether two base configs differ in nothing but the
// parts a routing reload replaces.
func routingOnlyChange(before string, after string) bool {
	a, errA := nonRoutingPart(before)
	b, errB := nonRoutingPart(after)
	return errA == nil && errB == nil && a == b
}

func nonRoutingPart(base string) (string, error) {
	var generic map[string]any
	if err := json.Unmarshal([]byte(base), &generic); err != nil {
		return "", err
	}
	delete(generic, "dns")
	if route, ok := generic["route"].(map[string]any); ok {
		delete(route, "rules")
		delete(route, "rule_set")
		if len(route) == 0 {
			delete(generic, "route")
		}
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
// kind has no in-place undo and needs the core started again. The routing
// objects and the config are absent: the core only hears of those once the
// commit went through.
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
	}
	if err != nil {
		logger.Error("failed to revert core after a failed commit: ", err)
	}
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
