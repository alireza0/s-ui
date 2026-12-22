package migration

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// to1_7_0 moves the route rules, the DNS servers and the DNS rules out of the
// stored base config into tables of their own, where the panel edits them one
// at a time the way it edits outbounds. The base config keeps everything else
// in its dns and route sections.
//
// Re-runnable: the lists are taken out of the config as they are moved, so a
// second run finds nothing left to move. Rows that are already in the tables,
// from a build that had them before this ran, stay, after the moved ones.
func to1_7_0(tx *gorm.DB) error {
	if err := tx.AutoMigrate(&model.RouteRule{}, &model.DnsServer{}, &model.DnsRule{}); err != nil {
		return err
	}
	value, exists, err := readSetting(tx, "config")
	if err != nil || !exists {
		return err
	}
	var root map[string]json.RawMessage
	if err = json.Unmarshal([]byte(value), &root); err != nil {
		fmt.Printf("routing: skipping, cannot parse config: %v\n", err)
		return nil
	}

	dns, err := configSection(root, "dns")
	if err != nil {
		fmt.Printf("routing: skipping, cannot parse dns: %v\n", err)
		return nil
	}
	route, err := configSection(root, "route")
	if err != nil {
		fmt.Printf("routing: skipping, cannot parse route: %v\n", err)
		return nil
	}

	servers, err := takeList(dns, "servers")
	if err != nil {
		return err
	}
	dnsRules, err := takeList(dns, "rules")
	if err != nil {
		return err
	}
	routeRules, err := takeList(route, "rules")
	if err != nil {
		return err
	}
	if servers == nil && dnsRules == nil && routeRules == nil {
		return nil
	}

	movedServers, err := moveDnsServers(tx, servers)
	if err != nil {
		return err
	}
	if err = moveRules(tx, "route_rules", routeRules); err != nil {
		return err
	}
	if err = moveRules(tx, "dns_rules", dnsRules); err != nil {
		return err
	}

	if err = putSection(root, "dns", dns); err != nil {
		return err
	}
	if err = putSection(root, "route", route); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	if err = writeSetting(tx, "config", string(encoded)); err != nil {
		return err
	}
	fmt.Printf("routing: moved %d route rule(s), %d DNS server(s) and %d DNS rule(s) into their own tables\n",
		len(routeRules), movedServers, len(dnsRules))
	return nil
}

// configSection decodes one object of the config, empty when it is absent or null.
func configSection(root map[string]json.RawMessage, key string) (map[string]json.RawMessage, error) {
	obj := map[string]json.RawMessage{}
	raw, ok := root[key]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return obj, nil
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	if obj == nil {
		obj = map[string]json.RawMessage{}
	}
	return obj, nil
}

// putSection writes a section back, leaving out one that ended up empty and
// was not there before.
func putSection(root map[string]json.RawMessage, key string, obj map[string]json.RawMessage) error {
	if _, had := root[key]; !had && len(obj) == 0 {
		return nil
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	root[key] = encoded
	return nil
}

// takeList removes key from obj and returns its entries. A list sing-box could
// not read either is kept where it is, for the operator to see.
func takeList(obj map[string]json.RawMessage, key string) ([]json.RawMessage, error) {
	raw, ok := obj[key]
	if !ok {
		return nil, nil
	}
	if len(raw) == 0 || string(raw) == "null" {
		delete(obj, key)
		return nil, nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		fmt.Printf("routing: leaving %s in the config, it is not a list: %v\n", key, err)
		return nil, nil
	}
	delete(obj, key)
	return list, nil
}

// moveRules inserts the rules ahead of any rows the table already holds,
// keeping their order.
func moveRules(tx *gorm.DB, table string, rules []json.RawMessage) error {
	if len(rules) == 0 {
		return nil
	}
	if err := tx.Exec("UPDATE "+table+" SET position = position + ?", len(rules)).Error; err != nil {
		return err
	}
	for i, rule := range rules {
		if err := tx.Exec("INSERT INTO "+table+" (name, position, rule) VALUES (?, ?, ?)", "", i, []byte(rule)).Error; err != nil {
			return err
		}
	}
	return nil
}

// moveDnsServers inserts the servers, skipping a tag the table already has: the
// core never loaded a config with a tag twice. A server with no tag gets the
// one the core gave it all along, its place in the list: other parts of the
// config may name it by that.
func moveDnsServers(tx *gorm.DB, servers []json.RawMessage) (int, error) {
	moved := 0
	for i, raw := range servers {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			fmt.Printf("routing: dropping DNS server %d, it is not an object: %v\n", i, err)
			continue
		}
		var serverType, tag string
		_ = json.Unmarshal(fields["type"], &serverType)
		_ = json.Unmarshal(fields["tag"], &tag)
		delete(fields, "type")
		delete(fields, "tag")
		delete(fields, "id")
		if tag == "" {
			tag = strconv.Itoa(i)
		}
		var count int64
		if err := tx.Raw("SELECT COUNT(*) FROM dns_servers WHERE tag = ?", tag).Scan(&count).Error; err != nil {
			return moved, err
		}
		if count > 0 {
			fmt.Printf("routing: DNS server [%s] is listed twice, keeping the first\n", tag)
			continue
		}
		options, err := json.MarshalIndent(fields, "", "  ")
		if err != nil {
			return moved, err
		}
		if err := tx.Exec("INSERT INTO dns_servers (type, tag, options) VALUES (?, ?, ?)", serverType, tag, options).Error; err != nil {
			return moved, err
		}
		moved++
	}
	return moved, nil
}
