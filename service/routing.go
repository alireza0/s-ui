package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// The route rules a new installation starts with. The last two stop proxy
// clients from using the server as a way into places only the server can
// reach: loopback, private and link-local addresses (the cloud metadata service
// among them) and the CGNAT range. Before they were there no rule looked at the
// destination at all, so the default direct outbound dialled 127.0.0.1 or an
// internal host for anyone holding proxy credentials.
//
// The order matters. The pair comes after hijack-dns, so that DNS sent to a
// private resolver address is still answered. resolve comes before reject,
// because ip_is_private and ip_cidr only match addresses: a destination given
// as a name (localhost) has none until it has been resolved, and would pass.
// The CGNAT range is listed twice because ip_cidr, unlike ip_is_private, does
// not recognise an address in its IPv4-mapped form (::ffff:100.64.0.0/106).
//
// The rules hold for everything that goes through the router, not only for
// what clients ask for: a Trojan fallback or a direct inbound aimed at an
// internal address needs a rule of its own placed above them. An operator who
// does want clients to reach the server's network deletes them in the panel.
// So does one who sends traffic on to an upstream that has to resolve names
// itself (Tor, say): resolve looks every name up on this server.
//
// Only new installations get them. Stored rules are the operator's, and an
// installation that relies on clients reaching the server's network would
// break on the update.
var defaultRouteRules = []model.RouteRule{
	{Name: "Sniff", Rule: json.RawMessage(`{"action":"sniff"}`)},
	{Name: "DNS", Rule: json.RawMessage(`{"protocol":["dns"],"action":"hijack-dns"}`)},
	{Name: "Resolve", Rule: json.RawMessage(`{"action":"resolve","server":"local"}`)},
	{Name: "Block private", Rule: json.RawMessage(`{"ip_is_private":true,"ip_cidr":["100.64.0.0/10","::ffff:100.64.0.0/106"],"action":"reject"}`)},
}

// The DNS servers a new installation starts with, and they serve the same end.
// hijack-dns answers the queries clients send through the proxy from the final
// DNS server, and resolve looks names up there too. With no server named, that
// was the host's own resolver: clients read its /etc/hosts, the private zones
// and the reverse lookups of the server's network. The final server
// (defaultConfig names it) is therefore a public one, over HTTPS so that the
// questions do not cross the network in the clear. "local" is kept for lookups
// whose answers never reach a client: what the core dials on its own behalf
// (outbound servers, rule-set downloads), and the resolve rule, which only
// feeds the private-address check after it and so keeps working where the
// public server cannot be reached.
var defaultDnsServers = []model.DnsServer{
	{Type: "local", Tag: "local", Options: json.RawMessage(`{}`)},
	{Type: "https", Tag: "public", Options: json.RawMessage(`{"server":"1.1.1.1"}`)},
}

// resetRouting puts the default route rules, DNS servers and DNS rules in
// place of whatever the tables hold. It goes with storing the default base
// config, which names the default servers.
func resetRouting(tx *gorm.DB) error {
	all := tx.Session(&gorm.Session{AllowGlobalUpdate: true})
	for _, m := range []any{&model.RouteRule{}, &model.DnsRule{}, &model.DnsServer{}} {
		if err := all.Delete(m).Error; err != nil {
			return err
		}
	}
	rules := slices.Clone(defaultRouteRules)
	for i := range rules {
		rules[i].Position = i
	}
	if err := tx.Create(&rules).Error; err != nil {
		return err
	}
	servers := slices.Clone(defaultDnsServers)
	return tx.Create(&servers).Error
}

// ruleTable is a table of ordered rules: route_rules or dns_rules. Both hold
// the same shape and are edited the same way; only the table, the place in the
// config and the way a rule is checked differ.
type ruleTable struct {
	table string
	// what the rules are called in messages
	label string
	// puts one rule into a config, for sing-box to read
	wrap func(rule json.RawMessage) string
}

var (
	routeRuleTable = ruleTable{
		table: "route_rules",
		label: "route rule",
		wrap:  func(rule json.RawMessage) string { return `{"route":{"rules":[` + string(rule) + `]}}` },
	}
	dnsRuleTable = ruleTable{
		table: "dns_rules",
		label: "DNS rule",
		wrap:  func(rule json.RawMessage) string { return `{"dns":{"rules":[` + string(rule) + `]}}` },
	}
)

// ruleRow reads both rule tables.
type ruleRow struct {
	Id       uint            `json:"id"`
	Name     string          `json:"name"`
	Enable   bool            `json:"enable"`
	Position int             `json:"-"`
	Rule     json.RawMessage `json:"rule"`
	// Stamp identifies the content of the row, for an edit or a deletion to send back.
	Stamp string `json:"stamp" gorm:"-"`
}

// ruleInput is a rule as the panel sends it.
type ruleInput struct {
	Id    uint            `json:"id"`
	Name  string          `json:"name"`
	Rule  json.RawMessage `json:"rule"`
	Stamp string          `json:"stamp"`
	// Enable is optional: without it a new rule is on, and an edited one stays
	// as it is.
	Enable *bool `json:"enable"`
}

// checkRowStamp refuses an edit or a deletion made from a page that shows an older content of
// the row, or another row: a restored backup may use the id for something
// else. An API client that sends no stamp is not checked.
func checkRowStamp(label string, stamp string, current string) error {
	if stamp == "" || stamp == current {
		return nil
	}
	return common.NewErrorf("the %s was changed since this page loaded it: open it again and make the change there", label)
}

func (r ruleRow) stamp() string {
	return ConfigStamp(fmt.Sprintf("%s\n%t\n%s", r.Name, r.Enable, r.Rule))
}

func (r ruleTable) list(db *gorm.DB) ([]ruleRow, error) {
	rows := []ruleRow{}
	err := db.Table(r.table).Order("position, id").Scan(&rows).Error
	for i := range rows {
		rows[i].Stamp = rows[i].stamp()
	}
	return rows, err
}

// rules gives the rules that are on in order, as sing-box reads them, and what
// each is called in messages.
func (r ruleTable) rules(db *gorm.DB) (rules []json.RawMessage, names []string, err error) {
	rows, err := r.list(db)
	if err != nil {
		return nil, nil, err
	}
	for i, row := range rows {
		if row.Enable {
			rules = append(rules, row.Rule)
			names = append(names, describe(r.label, i, row.Name))
		}
	}
	return rules, names, nil
}

// describe names a rule for a message: its place in the list, which is what the
// panel shows, and its name when it has one. Rules that are off count.
func describe(label string, index int, name string) string {
	desc := fmt.Sprintf("%s #%d", label, index+1)
	if name != "" {
		desc += " (" + name + ")"
	}
	return desc
}

// checkRule makes sure sing-box can read the rule, so that a typo is refused
// at the save and does not keep the core from starting. A rule that is off never
// gets to the core, and is only checked once it is turned on: turning it off is
// a way out for one that sing-box does not take any more.
func (r ruleTable) checkRule(rule json.RawMessage, enable bool) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rule, &fields); err != nil || fields == nil {
		return nil, common.NewErrorf("a %s must be an object", r.label)
	}
	compact, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	if enable && corePtr != nil {
		if err := corePtr.CheckOptions([]byte(r.wrap(compact))); err != nil {
			return nil, common.NewErrorf("invalid %s: %v", r.label, err)
		}
	}
	return compact, nil
}

func (r ruleTable) insert(tx *gorm.DB, inputs []ruleInput) error {
	var last struct{ Max *int }
	if err := tx.Table(r.table).Select("MAX(position) AS max").Scan(&last).Error; err != nil {
		return err
	}
	next := 0
	if last.Max != nil {
		next = *last.Max + 1
	}
	for i, in := range inputs {
		enable := in.Enable == nil || *in.Enable
		rule, err := r.checkRule(in.Rule, enable)
		if err != nil {
			return err
		}
		row := map[string]any{"name": strings.TrimSpace(in.Name), "enable": enable, "position": next + i, "rule": []byte(rule)}
		if err := tx.Table(r.table).Create(row).Error; err != nil {
			return err
		}
	}
	return nil
}

// Save applies one change to the table. The actions:
//
//	new      {name, rule}         appended at the end
//	edit     {id, name, rule}
//	del      {id, stamp}          or just the id
//	sort     {ids, from}          every id of the table, in the new order and in
//	                              the one the page showed; or just the new one
//	addbulk  [{name, rule}, ...]  appended at the end, in order
//	replace  [{name, rule}, ...]  in place of the whole table
//
// A rule may come with enable, see ruleInput.
func (r ruleTable) Save(tx *gorm.DB, act string, data json.RawMessage) error {
	switch act {
	case "new":
		var in ruleInput
		if err := json.Unmarshal(data, &in); err != nil {
			return err
		}
		return r.insert(tx, []ruleInput{in})
	case "addbulk", "replace":
		var inputs []ruleInput
		if err := json.Unmarshal(data, &inputs); err != nil {
			return err
		}
		if act == "replace" {
			if err := tx.Exec("DELETE FROM " + r.table).Error; err != nil {
				return err
			}
		}
		return r.insert(tx, inputs)
	case "edit":
		var in ruleInput
		if err := json.Unmarshal(data, &in); err != nil {
			return err
		}
		var stored []ruleRow
		if err := tx.Table(r.table).Where("id = ?", in.Id).Scan(&stored).Error; err != nil {
			return err
		}
		if len(stored) == 0 {
			return common.NewErrorf("%s %d does not exist any more: reload the page", r.label, in.Id)
		}
		if err := checkRowStamp(r.label, in.Stamp, stored[0].stamp()); err != nil {
			return err
		}
		enable := stored[0].Enable
		if in.Enable != nil {
			enable = *in.Enable
		}
		rule, err := r.checkRule(in.Rule, enable)
		if err != nil {
			return err
		}
		return tx.Table(r.table).Where("id = ?", in.Id).Updates(map[string]any{
			"name":   strings.TrimSpace(in.Name),
			"enable": enable,
			"rule":   []byte(rule),
		}).Error
	case "del":
		var in ruleInput
		if json.Unmarshal(data, &in.Id) != nil {
			if err := json.Unmarshal(data, &in); err != nil {
				return err
			}
		}
		var stored []ruleRow
		if err := tx.Table(r.table).Where("id = ?", in.Id).Scan(&stored).Error; err != nil {
			return err
		}
		if len(stored) == 0 {
			return nil
		}
		if err := checkRowStamp(r.label, in.Stamp, stored[0].stamp()); err != nil {
			return err
		}
		return tx.Exec("DELETE FROM "+r.table+" WHERE id = ?", in.Id).Error
	case "sort":
		var order struct {
			Ids  []uint `json:"ids"`
			From []uint `json:"from"`
		}
		if json.Unmarshal(data, &order.Ids) != nil {
			if err := json.Unmarshal(data, &order); err != nil {
				return err
			}
		}
		ids := order.Ids
		rows, err := r.list(tx)
		if err != nil {
			return err
		}
		// The page sends the order it shows. If that is not the whole table
		// as it stands, someone else changed it meanwhile, and placing only
		// some of the rules would leave the rest in an order nobody chose.
		stored := make([]uint, 0, len(rows))
		for _, row := range rows {
			stored = append(stored, row.Id)
		}
		// Nor may an order made from an old one undo a move it does not know.
		moved := order.From != nil && !slices.Equal(order.From, stored)
		sorted := slices.Clone(ids)
		slices.Sort(sorted)
		slices.Sort(stored)
		if moved || !slices.Equal(sorted, stored) {
			return common.NewErrorf("the %ss were changed since this page loaded them: reload the page", r.label)
		}
		for i, id := range ids {
			if err := tx.Exec("UPDATE "+r.table+" SET position = ? WHERE id = ?", i, id).Error; err != nil {
				return err
			}
		}
		return nil
	default:
		return common.NewErrorf("unknown action: %s", act)
	}
}

type RouteRuleService struct{}

func (s *RouteRuleService) GetAll() ([]ruleRow, error) {
	return routeRuleTable.list(database.GetDB())
}

// routeImport is what the rule import and the rule-set presets send: rules
// together with the rule-sets they match on, and maybe a final outbound. The
// rules are in the table and the rest in the base config, and the two have to
// change together: either one alone names what the other does not have yet.
type routeImport struct {
	// merge adds to what is there; replace puts the import in its place
	Mode    string            `json:"mode"`
	Rules   []ruleInput       `json:"rules"`
	RuleSet []json.RawMessage `json:"rule_set"`
	Final   string            `json:"final"`
}

// Import applies a routeImport. A rule-set whose tag is already there is
// kept, not doubled, when merging.
func (s *RouteRuleService) Import(tx *gorm.DB, data json.RawMessage) error {
	var in routeImport
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	replace := false
	switch in.Mode {
	case "replace":
		replace = true
	case "", "merge":
	default:
		return common.NewErrorf("unknown import mode: %s", in.Mode)
	}

	config, err := storedConfig(tx)
	if err != nil {
		return err
	}
	var root map[string]json.RawMessage
	if err = json.Unmarshal([]byte(config), &root); err != nil {
		return common.NewErrorf("the stored config cannot be read: %v", err)
	}
	route := map[string]json.RawMessage{}
	if raw, ok := root["route"]; ok && len(raw) > 0 && string(raw) != "null" {
		if err = json.Unmarshal(raw, &route); err != nil {
			return common.NewErrorf("route: %v", err)
		}
	}
	if route == nil {
		route = map[string]json.RawMessage{}
	}
	var ruleSets []json.RawMessage
	if !replace {
		if raw, ok := route["rule_set"]; ok && len(raw) > 0 && string(raw) != "null" {
			if err = json.Unmarshal(raw, &ruleSets); err != nil {
				return common.NewErrorf("route.rule_set: %v", err)
			}
		}
	}
	known := map[string]bool{}
	for _, rs := range ruleSets {
		tags, _ := ruleSetTags(rs)
		for _, tag := range tags {
			known[tag] = true
		}
	}
	for _, rs := range in.RuleSet {
		tags, err := ruleSetTags(rs)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(tags, func(tag string) bool { return known[tag] }) {
			continue
		}
		for _, tag := range tags {
			known[tag] = true
		}
		ruleSets = append(ruleSets, rs)
	}
	if len(ruleSets) > 0 {
		route["rule_set"], _ = json.Marshal(ruleSets)
	} else {
		delete(route, "rule_set")
	}
	if in.Final != "" {
		route["final"], _ = json.Marshal(in.Final)
	}
	root["route"], _ = json.Marshal(route)
	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	if err = writeStoredConfig(tx, string(encoded)); err != nil {
		return err
	}

	if replace {
		return routeRuleTable.Save(tx, "replace", mustMarshal(in.Rules))
	}
	return routeRuleTable.insert(tx, in.Rules)
}

// ruleSetTags reads the tag of a rule-set, which sing-box takes as one name or
// as a list: a rule-set of several stands for one per tag.
func ruleSetTags(ruleSet json.RawMessage) ([]string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(ruleSet, &fields); err != nil || fields == nil {
		return nil, common.NewError("a rule-set must be an object")
	}
	var tags []string
	if json.Unmarshal(fields["tag"], &tags) == nil && len(tags) > 0 {
		return tags, nil
	}
	var tag string
	if json.Unmarshal(fields["tag"], &tag) != nil || tag == "" {
		return nil, common.NewError("a rule-set needs a tag")
	}
	return []string{tag}, nil
}

func mustMarshal(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
}

// writeStoredConfig stores the base config, adding its row if there is none.
func writeStoredConfig(tx *gorm.DB, config string) error {
	res := tx.Model(model.Setting{}).Where("key = ?", "config").Update("value", config)
	if res.Error != nil || res.RowsAffected > 0 {
		return res.Error
	}
	return tx.Create(&model.Setting{Key: "config", Value: config}).Error
}

func (s *RouteRuleService) Save(tx *gorm.DB, act string, data json.RawMessage) error {
	return routeRuleTable.Save(tx, act, data)
}

type DnsRuleService struct{}

func (s *DnsRuleService) GetAll() ([]ruleRow, error) {
	return dnsRuleTable.list(database.GetDB())
}

func (s *DnsRuleService) Save(tx *gorm.DB, act string, data json.RawMessage) error {
	return dnsRuleTable.Save(tx, act, data)
}

type DnsServerService struct{}

func (s *DnsServerService) GetAll() ([]map[string]json.RawMessage, error) {
	servers := []model.DnsServer{}
	if err := database.GetDB().Model(model.DnsServer{}).Order("id").Find(&servers).Error; err != nil {
		return nil, err
	}
	data := make([]map[string]json.RawMessage, 0, len(servers))
	for _, server := range servers {
		full, err := server.MarshalFull()
		if err != nil {
			return nil, err
		}
		stamp, err := dnsServerStamp(server)
		if err != nil {
			return nil, err
		}
		full["stamp"] = mustMarshal(stamp)
		data = append(data, full)
	}
	return data, nil
}

// dnsServerStamp identifies the content of a DNS server, as ruleRow.Stamp does
// that of a rule.
func dnsServerStamp(server model.DnsServer) (string, error) {
	config, err := server.MarshalJSON()
	return ConfigStamp(string(config)), err
}

func (s *DnsServerService) GetAllConfig(db *gorm.DB) ([]json.RawMessage, error) {
	servers := []model.DnsServer{}
	if err := db.Model(model.DnsServer{}).Order("id").Find(&servers).Error; err != nil {
		return nil, err
	}
	configs := make([]json.RawMessage, 0, len(servers))
	for _, server := range servers {
		config, err := server.MarshalJSON()
		if err != nil {
			return nil, err
		}
		configs = append(configs, config)
	}
	return configs, nil
}

func (s *DnsServerService) Save(tx *gorm.DB, act string, data json.RawMessage) error {
	switch act {
	case "new", "edit":
		var in map[string]json.RawMessage
		if err := json.Unmarshal(data, &in); err != nil {
			return err
		}
		var stamp string
		_ = json.Unmarshal(in["stamp"], &stamp)
		delete(in, "stamp")
		var server model.DnsServer
		if err := server.UnmarshalJSON(mustMarshal(in)); err != nil {
			return err
		}
		if act == "new" {
			server.Id = 0
		}
		if server.Tag == "" {
			return common.NewError("a DNS server needs a tag")
		}
		config, err := server.MarshalJSON()
		if err != nil {
			return err
		}
		if corePtr != nil {
			if err := corePtr.CheckOptions([]byte(`{"dns":{"servers":[` + string(config) + `]}}`)); err != nil {
				return common.NewErrorf("invalid DNS server: %v", err)
			}
		}
		var count int64
		if err := tx.Model(model.DnsServer{}).Where("tag = ? AND id <> ?", server.Tag, server.Id).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return common.NewErrorf("tag [%s] is already used by another DNS server", server.Tag)
		}
		if act == "edit" {
			var old model.DnsServer
			if err := tx.Where("id = ?", server.Id).First(&old).Error; err != nil {
				return err
			}
			current, err := dnsServerStamp(old)
			if err != nil {
				return err
			}
			if err = checkRowStamp("DNS server", stamp, current); err != nil {
				return err
			}
			if old.Tag != server.Tag {
				if err := checkDnsServerReferences(tx, old.Tag); err != nil {
					return err
				}
			}
		}
		return tx.Save(&server).Error
	case "del":
		var tag string
		if err := json.Unmarshal(data, &tag); err != nil {
			return err
		}
		if err := checkDnsServerReferences(tx, tag); err != nil {
			return err
		}
		return tx.Where("tag = ?", tag).Delete(model.DnsServer{}).Error
	default:
		return common.NewErrorf("unknown action: %s", act)
	}
}

// checkDnsServerReferences refuses to remove or rename a DNS server that some
// part of the config still names. sing-box does not start with a reference to
// a server it does not have.
func checkDnsServerReferences(tx *gorm.DB, tag string) error {
	refs, err := dnsServerReferences(tx, tag)
	if err != nil || len(refs) == 0 {
		return err
	}
	return common.NewErrorf("DNS server [%s] is used by %s; change that first", tag, strings.Join(refs, ", "))
}

func dnsServerReferences(tx *gorm.DB, tag string) ([]string, error) {
	var refs []string

	config, err := storedConfig(tx)
	if err != nil {
		return nil, err
	}
	var root map[string]any
	if json.Unmarshal([]byte(config), &root) == nil {
		if dns, ok := root["dns"].(map[string]any); ok && dns["final"] == tag {
			refs = append(refs, "dns.final")
		}
		if route, ok := root["route"].(map[string]any); ok && resolverNames(route["default_domain_resolver"], tag) {
			refs = append(refs, "route.default_domain_resolver")
		}
		// ntp, the http clients and whatever else dials something
		if findResolver(root, tag) {
			refs = append(refs, "the base config")
		}
	}

	rows, err := dnsRuleTable.list(tx)
	if err != nil {
		return nil, err
	}
	for i, row := range rows {
		var rule struct {
			Server string `json:"server"`
		}
		// preferred_by names a DNS server here, not an outbound
		if json.Unmarshal(row.Rule, &rule) == nil && rule.Server == tag || rulePrefers(row.Rule, tag) {
			refs = append(refs, describe(dnsRuleTable.label, i, row.Name))
		}
	}
	rows, err = routeRuleTable.list(tx)
	if err != nil {
		return nil, err
	}
	for i, row := range rows {
		var rule struct {
			Action string `json:"action"`
			Server string `json:"server"`
		}
		if json.Unmarshal(row.Rule, &rule) == nil && rule.Action == "resolve" && rule.Server == tag {
			refs = append(refs, describe(routeRuleTable.label, i, row.Name))
		}
	}

	for _, kind := range []struct {
		label   string
		model   any
		columns string
	}{
		{"outbound", &model.Outbound{}, "tag, options"},
		{"endpoint", &model.Endpoint{}, "tag, options"},
		{"DNS server", &model.DnsServer{}, "tag, options"},
		{"inbound", &model.Inbound{}, "tag, options"},
		{"service", &model.Service{}, "tag, options"},
		// the handshake of a Reality server, say
		{"TLS", &model.Tls{}, "name AS tag, server AS options"},
	} {
		var objs []struct {
			Tag     string
			Options json.RawMessage
		}
		if err := tx.Model(kind.model).Select(kind.columns).Scan(&objs).Error; err != nil {
			return nil, err
		}
		for _, obj := range objs {
			var options map[string]any
			if json.Unmarshal(obj.Options, &options) == nil && findResolver(options, tag) {
				refs = append(refs, kind.label+" ["+obj.Tag+"]")
			}
		}
	}
	return refs, nil
}

// findResolver looks through a decoded object, at any depth, for a
// domain_resolver that names tag, or the stun_domain_resolver of a Hysteria2
// realm. The default_domain_resolver of the route is
// reported apart, under its own name.
func findResolver(value any, tag string) bool {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if (key == "domain_resolver" || key == "stun_domain_resolver") && resolverNames(child, tag) {
				return true
			}
			if key == "default_domain_resolver" {
				continue
			}
			if findResolver(child, tag) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if findResolver(child, tag) {
				return true
			}
		}
	}
	return false
}

// resolverNames tells whether a domain resolver option, written as a bare tag
// or as an object with a server, names tag.
func resolverNames(value any, tag string) bool {
	switch v := value.(type) {
	case string:
		return v == tag
	case map[string]any:
		return v["server"] == tag
	}
	return false
}

// routingLists are the lists the tables hold, in the shape GetConfig puts them
// into the dns and route sections.
type routingLists struct {
	dnsServers []json.RawMessage
	dnsRules   []json.RawMessage
	routeRules []json.RawMessage
	// what the rules are called in messages, see nameRules
	dnsRuleNames   []string
	routeRuleNames []string
}

// ruleIndex is how the core names a rule in an error. A sub rule is one inside a
// logical rule, which it names as well.
var ruleIndex = regexp.MustCompile(`(?i)\b(?:(dns|route|sub) )?rule\[(\d+)\]`)

// nameRules puts what the panel calls a rule in place of the index an error of
// the core has for it. The core counts from zero, and does not know of the
// rules that are off.
func (l *routingLists) nameRules(err error) error {
	text := ruleIndex.ReplaceAllStringFunc(err.Error(), func(found string) string {
		parts := ruleIndex.FindStringSubmatch(found)
		names := l.routeRuleNames
		switch strings.ToLower(parts[1]) {
		case "sub":
			return found
		case "dns":
			names = l.dnsRuleNames
		}
		if i, err := strconv.Atoi(parts[2]); err == nil && i < len(names) {
			return names[i]
		}
		return found
	})
	return errors.New(text)
}

func loadRoutingLists(db *gorm.DB) (*routingLists, error) {
	var lists routingLists
	var err error
	if lists.dnsServers, err = (&DnsServerService{}).GetAllConfig(db); err != nil {
		return nil, err
	}
	if lists.dnsRules, lists.dnsRuleNames, err = dnsRuleTable.rules(db); err != nil {
		return nil, err
	}
	if lists.routeRules, lists.routeRuleNames, err = routeRuleTable.rules(db); err != nil {
		return nil, err
	}
	return &lists, nil
}

// defaultRoutingLists are the lists of a new installation, the ones
// resetRouting stores.
func defaultRoutingLists() (*routingLists, error) {
	var lists routingLists
	for _, server := range defaultDnsServers {
		config, err := server.MarshalJSON()
		if err != nil {
			return nil, err
		}
		lists.dnsServers = append(lists.dnsServers, config)
	}
	for i, rule := range defaultRouteRules {
		lists.routeRules = append(lists.routeRules, rule.Rule)
		lists.routeRuleNames = append(lists.routeRuleNames, describe(routeRuleTable.label, i, rule.Name))
	}
	return &lists, nil
}

// withList sets key of a config section to list, or leaves it out when the
// list is empty. A section that is absent and gets nothing stays absent.
func withList(section json.RawMessage, key string, list []json.RawMessage) (json.RawMessage, error) {
	obj := map[string]json.RawMessage{}
	if len(section) > 0 && string(section) != "null" {
		if err := json.Unmarshal(section, &obj); err != nil {
			return nil, err
		}
		if obj == nil {
			obj = map[string]json.RawMessage{}
		}
	}
	if len(list) == 0 {
		if _, had := obj[key]; !had {
			return section, nil
		}
		delete(obj, key)
	} else {
		encoded, err := json.Marshal(list)
		if err != nil {
			return nil, err
		}
		obj[key] = encoded
	}
	return json.Marshal(obj)
}

// apply puts the lists into the config.
func (l *routingLists) apply(config *SingBoxConfig) error {
	var err error
	if config.Dns, err = withList(config.Dns, "servers", l.dnsServers); err != nil {
		return common.NewErrorf("dns: %v", err)
	}
	if config.Dns, err = withList(config.Dns, "rules", l.dnsRules); err != nil {
		return common.NewErrorf("dns: %v", err)
	}
	if config.Route, err = withList(config.Route, "rules", l.routeRules); err != nil {
		return common.NewErrorf("route: %v", err)
	}
	return nil
}

// checkBaseConfigLists refuses a base config that carries a list the tables
// hold. Saved as it is, the list would be silently replaced by the table when
// the core is built.
func checkBaseConfigLists(config json.RawMessage) error {
	var root struct {
		Dns   map[string]json.RawMessage `json:"dns"`
		Route map[string]json.RawMessage `json:"route"`
	}
	if json.Unmarshal(config, &root) != nil {
		return nil
	}
	var found []string
	if _, ok := root.Dns["servers"]; ok {
		found = append(found, "dns.servers")
	}
	if _, ok := root.Dns["rules"]; ok {
		found = append(found, "dns.rules")
	}
	if _, ok := root.Route["rules"]; ok {
		found = append(found, "route.rules")
	}
	if len(found) == 0 {
		return nil
	}
	return common.NewErrorf("%s are not part of the base config: save them as dnsservers, dnsrules and rules", strings.Join(found, ", "))
}
