package service

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// storedConfig loads the base config that the core is built from, falling
// back to the default one while the database has no row for it yet.
func storedConfig(tx *gorm.DB) (string, error) {
	config, _, err := storedConfigRow(tx)
	return config, err
}

// storedConfigRow is storedConfig, and whether the row is there at all.
func storedConfigRow(tx *gorm.DB) (string, bool, error) {
	var setting model.Setting
	err := tx.Model(model.Setting{}).Where("key = ?", "config").First(&setting).Error
	if database.IsNotFound(err) {
		return defaultValueMap["config"], false, nil
	}
	return setting.Value, err == nil, err
}

// tagUse is what the stored config does with the tag of an outbound or an
// endpoint.
type tagUse struct {
	// refs names the places that use it.
	refs []string
	// routing and box tell of the places that look the tag up once and keep the
	// object they get, which an edit closes. A routing reload makes those of
	// routing look again: the preferred_by of a rule, what a DNS server or the
	// HTTP client of a rule-set dials through. Those of box, ntp for one, need
	// the core started again.
	routing, box bool
	// held is box for an endpoint, which is kept in more places than an
	// outbound: as route.final, in a preferred_by, and as what a DNS server
	// takes its settings from. A running core must not have such an endpoint
	// swapped: they would go on asking the closed one, which prefers no
	// destination, so a rule silently stops matching and its traffic falls
	// through to the rules below it. The edit is stored and the core restarted
	// instead.
	held bool
}

// routeReferences finds what in the stored config sends traffic to tag, or asks
// tag through preferred_by which destinations it would take. sing-box refuses
// to build a box whose route rules name an outbound that does not exist, so
// dropping such a tag would keep the core from starting again. The outbound of
// a rule is not kept by anything: the router finds it by tag anew for each
// connection.
func routeReferences(tx *gorm.DB, tag string) (use tagUse, err error) {
	config, err := storedConfig(tx)
	if err != nil {
		return use, err
	}
	var parsed struct {
		Route *struct {
			Final string `json:"final"`
		} `json:"route"`
	}
	// A config the panel cannot read is checked by sing-box itself.
	if json.Unmarshal([]byte(config), &parsed) == nil && parsed.Route != nil && parsed.Route.Final == tag {
		use.refs = append(use.refs, "route.final")
		use.held = true
	}
	// The HTTP clients, ntp and whatever else of it dials through something.
	var base map[string]any
	if json.Unmarshal([]byte(config), &base) == nil {
		inRouting, inBox := baseDialsThrough(base, tag)
		if inRouting || inBox {
			use.refs = append(use.refs, "the base config")
		}
		use.routing, use.box = inRouting, inBox
		use.held = use.held || inBox
	}
	rows, err := routeRuleTable.list(tx)
	if err != nil {
		return use, err
	}
	for i, row := range rows {
		// Only the top-level rule carries the action: the sub-rules of a
		// logical rule are pure matchers.
		var rule struct {
			Action   string `json:"action"`
			Outbound string `json:"outbound"`
		}
		if json.Unmarshal(row.Rule, &rule) != nil {
			continue
		}
		routes := false
		switch rule.Action {
		case "", "route", "bypass":
			routes = rule.Outbound == tag
		}
		prefers := rulePrefers(row.Rule, tag)
		// A rule that is off counts too: it could not be turned on again with
		// what it names gone. But the core has no part of it.
		if routes || prefers {
			use.refs = append(use.refs, describe(routeRuleTable.label, i, row.Name))
		}
		prefers = prefers && row.Enable
		use.routing = use.routing || prefers
		use.held = use.held || prefers
	}
	// A DNS server may ask its questions through the outbound, or take its
	// settings from the endpoint.
	var servers []model.DnsServer
	if err = tx.Order("id").Find(&servers).Error; err != nil {
		return use, err
	}
	for _, server := range servers {
		var options struct {
			Detour   string `json:"detour"`
			Endpoint string `json:"endpoint"`
		}
		if json.Unmarshal(server.Options, &options) != nil || options.Detour != tag && options.Endpoint != tag {
			continue
		}
		use.refs = append(use.refs, "DNS server ["+server.Tag+"]")
		use.routing = use.routing || options.Detour == tag
		use.held = use.held || options.Endpoint == tag
	}
	return use, nil
}

// storedTag finds the tag that the row an edit is about to change has now. table
// is the model it is a row of. The tag is empty when there is no such row.
func storedTag(tx *gorm.DB, table any, data json.RawMessage) (tag string, err error) {
	// read the way the models read it
	var edited map[string]any
	if err = json.Unmarshal(data, &edited); err != nil {
		return "", err
	}
	id, _ := edited["id"].(float64)
	err = tx.Model(table).Select("tag").Where("id = ?", uint(id)).Find(&tag).Error
	return tag, err
}

// useOfEdited finds the stored tag of the outbound or endpoint an edit is about
// to change, and what uses it, see storedTag.
func useOfEdited(tx *gorm.DB, table any, data json.RawMessage) (tag string, use tagUse, err error) {
	tag, err = storedTag(tx, table, data)
	if err != nil || tag == "" {
		return "", use, err
	}
	use, err = routeReferences(tx, tag)
	return tag, use, err
}

// baseDialsThrough tells which parts of the base config name tag as their
// detour or endpoint: those a routing reload builds again, and the others. An HTTP client
// is built again for the rule-sets, but not for anything else that uses it.
func baseDialsThrough(base map[string]any, tag string) (routing bool, box bool) {
	detours := func(value any) bool {
		return findNamed(value, "detour", tag) || findNamed(value, "download_detour", tag)
	}
	var clients []string
	list, _ := base["http_clients"].([]any)
	for _, client := range list {
		if fields, _ := client.(map[string]any); detours(client) {
			name, _ := fields["tag"].(string)
			clients = append(clients, name)
			routing = true
		}
	}
	for section, value := range base {
		switch section {
		case "http_clients":
		case "dns", "route":
			routing = routing || detours(value)
		default:
			// a Tailscale certificate provider names its endpoint
			box = box || detours(value) || findNamed(value, "endpoint", tag) || slices.ContainsFunc(clients, func(client string) bool {
				return client != "" && findNamed(value, "http_client", client)
			})
		}
	}
	return routing, box
}

// rulePrefers reports whether tag is named by a preferred_by condition of the
// rule itself or of any sub-rule, however deep logical rules nest them.
func rulePrefers(rawRule json.RawMessage, tag string) bool {
	var rule struct {
		PreferredBy json.RawMessage   `json:"preferred_by"`
		Rules       []json.RawMessage `json:"rules"`
	}
	if json.Unmarshal(rawRule, &rule) != nil {
		return false
	}
	// sing-box accepts a bare tag as well as a list of tags here
	var tags []string
	var single string
	if json.Unmarshal(rule.PreferredBy, &single) == nil {
		tags = []string{single}
	} else {
		_ = json.Unmarshal(rule.PreferredBy, &tags)
	}
	if slices.Contains(tags, tag) {
		return true
	}
	for _, subRule := range rule.Rules {
		if rulePrefers(subRule, tag) {
			return true
		}
	}
	return false
}

// checkRouteReferences refuses to remove or rename tag while the route still
// points at it, unless another outbound or endpoint keeps answering to it.
func checkRouteReferences(tx *gorm.DB, kind string, tag string) error {
	if tag == "" {
		return nil
	}
	use, err := routeReferences(tx, tag)
	if err != nil || len(use.refs) == 0 {
		return err
	}
	var outbounds, endpoints int64
	if err = tx.Model(model.Outbound{}).Where("tag = ?", tag).Count(&outbounds).Error; err != nil {
		return err
	}
	if err = tx.Model(model.Endpoint{}).Where("tag = ?", tag).Count(&endpoints).Error; err != nil {
		return err
	}
	if outbounds+endpoints > 1 {
		return nil
	}
	return common.NewErrorf("%s [%s] is used by %s; change that first", kind, tag, strings.Join(use.refs, ", "))
}

// checkTagUnused refuses tag when the other table (outbounds for an endpoint,
// endpoints for an outbound) already has a row with it. sing-box keeps both
// kinds in one tag namespace: it does not load a config that has a tag twice,
// and a running core resolves such a tag to the outbound, not the endpoint.
func checkTagUnused(tx *gorm.DB, other interface{}, kind string, tag string) error {
	var count int64
	if err := tx.Model(other).Where("tag = ?", tag).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return common.NewErrorf("tag [%s] is already used by an %s", tag, kind)
	}
	return nil
}

// checkRuleSelectors refuses a rename of an inbound, endpoint or client while
// a route or DNS rule picks it out by the old name only. sing-box has no
// objection to a rule that names an inbound or user it does not know: such a
// rule simply never matches, so whatever it imposed on the object would be
// dropped without a word. A rule that lists the new name as well goes on
// matching after the rename.
func checkRuleSelectors(tx *gorm.DB, kind string, selector string, oldName string, newName string) error {
	if oldName == "" || oldName == newName {
		return nil
	}
	var refs []string
	for _, table := range []ruleTable{routeRuleTable, dnsRuleTable} {
		rows, err := table.list(tx)
		if err != nil {
			return err
		}
		for i, row := range rows {
			if selectsOnly(row.Rule, selector, oldName, newName) {
				refs = append(refs, describe(table.label, i, row.Name))
			}
		}
	}
	if len(refs) == 0 {
		return nil
	}
	return common.NewErrorf("%s [%s] is selected by %s; add [%s] to the rule first", kind, oldName, strings.Join(refs, ", "), newName)
}

// selectsOnly tells whether the selector list of a rule, or of any sub-rule
// of a logical rule, holds oldName without newName beside it, which is the
// case where the rename would leave the rule matching nothing.
func selectsOnly(rawRule json.RawMessage, selector string, oldName string, newName string) bool {
	var rule map[string]json.RawMessage
	if json.Unmarshal(rawRule, &rule) != nil {
		return false
	}
	// sing-box reads the selector as a list of names or as one bare name.
	var names []string
	if json.Unmarshal(rule[selector], &names) != nil {
		var name string
		if json.Unmarshal(rule[selector], &name) == nil {
			names = []string{name}
		}
	}
	if slices.Contains(names, oldName) && !slices.Contains(names, newName) {
		return true
	}
	var subRules []json.RawMessage
	if json.Unmarshal(rule["rules"], &subRules) != nil {
		return false
	}
	for _, subRule := range subRules {
		if selectsOnly(subRule, selector, oldName, newName) {
			return true
		}
	}
	return false
}

// findNamed looks through a decoded object, at any depth, for a key that names
// tag.
func findNamed(value any, key string, tag string) bool {
	switch v := value.(type) {
	case map[string]any:
		for k, child := range v {
			if k == key && child == tag || findNamed(child, key, tag) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if findNamed(child, key, tag) {
				return true
			}
		}
	}
	return false
}

// dnsServerOfService finds a DNS server that takes its settings from the
// service, which only one of type resolved can give. The tag is empty when
// there is none.
func dnsServerOfService(tx *gorm.DB, tag string) (string, error) {
	var servers []model.DnsServer
	if err := tx.Order("id").Find(&servers).Error; err != nil {
		return "", err
	}
	for _, server := range servers {
		var options struct {
			Service string `json:"service"`
		}
		if json.Unmarshal(server.Options, &options) == nil && options.Service != "" && options.Service == tag {
			return server.Tag, nil
		}
	}
	return "", nil
}

// checkServiceReferences refuses to remove a service that a DNS server takes
// its settings from, or to turn it into something else.
func checkServiceReferences(tx *gorm.DB, tag string) error {
	server, err := dnsServerOfService(tx, tag)
	if err != nil || server == "" {
		return err
	}
	return common.NewErrorf("service [%s] is used by DNS server [%s]; change that first", tag, server)
}

// editedServiceIsHeld tells whether a DNS server takes its settings from the
// service an edit is about to change. It registers with the service once, when
// it starts, and never hears from the one that takes its place: the core has to
// be started again.
func editedServiceIsHeld(tx *gorm.DB, data json.RawMessage) (bool, error) {
	tag, err := storedTag(tx, model.Service{}, data)
	if err != nil || tag == "" {
		return false, err
	}
	server, err := dnsServerOfService(tx, tag)
	return server != "", err
}
