package service

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// storedConfig loads the base config that the core is built from, falling
// back to the default one while the database has no row for it yet.
func storedConfig(tx *gorm.DB) (string, error) {
	var setting model.Setting
	err := tx.Model(model.Setting{}).Where("key = ?", "config").First(&setting).Error
	if database.IsNotFound(err) {
		return defaultValueMap["config"], nil
	}
	return setting.Value, err
}

// routeReferences lists the places in the stored route config that send
// traffic to tag, or that ask tag through preferred_by which destinations it
// would take. sing-box refuses to build a box whose route rules name an
// outbound that does not exist, so dropping such a tag would keep the core
// from starting again.
//
// held tells the two kinds of reference apart. route.final naming an endpoint
// and preferred_by are resolved a single time, while the core starts, and keep
// the object they got then for as long as that core runs. The outbound of a
// rule is not held: the router finds it by tag anew for each connection.
func routeReferences(tx *gorm.DB, tag string) (refs []string, held bool, err error) {
	config, err := storedConfig(tx)
	if err != nil {
		return nil, false, err
	}
	var parsed struct {
		Route *struct {
			Final string            `json:"final"`
			Rules []json.RawMessage `json:"rules"`
		} `json:"route"`
	}
	if err = json.Unmarshal([]byte(config), &parsed); err != nil || parsed.Route == nil {
		// A config the panel cannot read is checked by sing-box itself.
		return nil, false, nil
	}
	if parsed.Route.Final == tag {
		refs = append(refs, "route.final")
		held = true
	}
	for i, rawRule := range parsed.Route.Rules {
		// Only the top-level rule carries the action: the sub-rules of a
		// logical rule are pure matchers.
		var rule struct {
			Action   string `json:"action"`
			Outbound string `json:"outbound"`
		}
		if json.Unmarshal(rawRule, &rule) != nil {
			continue
		}
		routes := false
		switch rule.Action {
		case "", "route", "bypass":
			routes = rule.Outbound == tag
		}
		prefers := rulePrefers(rawRule, tag)
		if routes || prefers {
			refs = append(refs, "route.rules["+strconv.Itoa(i)+"]")
		}
		held = held || prefers
	}
	return refs, held, nil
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
	refs, _, err := routeReferences(tx, tag)
	if err != nil || len(refs) == 0 {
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
	return common.NewErrorf("%s [%s] is used by %s; update the route first", kind, tag, strings.Join(refs, ", "))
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
	config, err := storedConfig(tx)
	if err != nil {
		return err
	}
	type ruleList struct {
		Rules []json.RawMessage `json:"rules"`
	}
	var parsed struct {
		Route ruleList `json:"route"`
		DNS   ruleList `json:"dns"`
	}
	if json.Unmarshal([]byte(config), &parsed) != nil {
		// A config the panel cannot read is checked by sing-box itself.
		return nil
	}
	var refs []string
	for i, rule := range parsed.Route.Rules {
		if selectsOnly(rule, selector, oldName, newName) {
			refs = append(refs, "route.rules["+strconv.Itoa(i)+"]")
		}
	}
	for i, rule := range parsed.DNS.Rules {
		if selectsOnly(rule, selector, oldName, newName) {
			refs = append(refs, "dns.rules["+strconv.Itoa(i)+"]")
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
