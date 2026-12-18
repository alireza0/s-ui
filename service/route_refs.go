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
	var setting model.Setting
	err = tx.Model(model.Setting{}).Where("key = ?", "config").First(&setting).Error
	config := setting.Value
	if database.IsNotFound(err) {
		config = defaultValueMap["config"]
	} else if err != nil {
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
