package database

import (
	"encoding/json"
	"strings"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// An uploaded database is written by whoever made the file, not by the
// operator who restores it, and the restart that follows an import starts the
// core on it without anyone having looked at it. sing-box options that start a
// program or write files on the host must therefore not come from the file:
// they are removed from the imported rows, and the operator can put them back
// by hand after the restore. Options the operator saves later are untouched.
var (
	// torHostOptions start a program (executable_path, with extra_args) or
	// write files (data_directory, a Log line in torrc).
	torHostOptions = []string{"executable_path", "extra_args", "data_directory", "torrc"}
	// endpointHostOptions run a wrapper program (OpenConnect csd/hip/tncc),
	// open a shell to the tailnet (Tailscale ssh_server) or pick where state
	// is written.
	endpointHostOptions = []string{"wrapper_path", "ssh_server", "state_directory"}
	// tlsHostOptions: ACME writes the issued certificates into data_directory.
	tlsHostOptions = []string{"data_directory"}
	// configHostOptions are paths of the base config whose files sing-box
	// creates, appends to or downloads and unpacks an archive into.
	configHostOptions = [][]string{
		{"log", "output"},
		{"experimental", "cache_file", "path"},
		{"experimental", "clash_api", "external_ui"},
		{"experimental", "clash_api", "external_ui_download_url"},
		{"experimental", "clash_api", "external_ui_download_detour"},
		{"ntp", "write_to_system"},
	}
)

// stripImportedHostOptions removes the options above from the database that
// was just imported, and returns a description of each removal.
func stripImportedHostOptions(tx *gorm.DB) ([]string, error) {
	var removed []string
	note := func(what string) {
		logger.Warning("import: removed ", what, " (set it again by hand if it is wanted)")
		removed = append(removed, what)
	}

	var outbounds []model.Outbound
	if err := tx.Where("type = ?", "tor").Find(&outbounds).Error; err != nil {
		return nil, common.NewErrorf("Error reading outbounds: %v", err)
	}
	for _, outbound := range outbounds {
		options, keys, err := dropKeys(outbound.Options, torHostOptions, false)
		if err != nil {
			return nil, common.NewErrorf("Error reading outbound %s: %v", outbound.Tag, err)
		}
		if len(keys) == 0 {
			continue
		}
		if err := tx.Model(&model.Outbound{}).Where("id = ?", outbound.Id).Update("options", options).Error; err != nil {
			return nil, err
		}
		note("outbound " + outbound.Tag + ": " + strings.Join(keys, ", "))
	}

	var endpoints []model.Endpoint
	if err := tx.Find(&endpoints).Error; err != nil {
		return nil, common.NewErrorf("Error reading endpoints: %v", err)
	}
	for _, endpoint := range endpoints {
		options, keys, err := dropKeys(endpoint.Options, endpointHostOptions, true)
		if err != nil {
			return nil, common.NewErrorf("Error reading endpoint %s: %v", endpoint.Tag, err)
		}
		if len(keys) == 0 {
			continue
		}
		if err := tx.Model(&model.Endpoint{}).Where("id = ?", endpoint.Id).Update("options", options).Error; err != nil {
			return nil, err
		}
		note("endpoint " + endpoint.Tag + ": " + strings.Join(keys, ", "))
	}

	var tlsRows []model.Tls
	if err := tx.Find(&tlsRows).Error; err != nil {
		return nil, common.NewErrorf("Error reading tls: %v", err)
	}
	for _, row := range tlsRows {
		server, keys, err := dropKeys(row.Server, tlsHostOptions, true)
		if err != nil {
			return nil, common.NewErrorf("Error reading tls %s: %v", row.Name, err)
		}
		if len(keys) == 0 {
			continue
		}
		if err := tx.Model(&model.Tls{}).Where("id = ?", row.Id).Update("server", server).Error; err != nil {
			return nil, err
		}
		note("tls " + row.Name + ": " + strings.Join(keys, ", "))
	}

	var config model.Setting
	if err := tx.Where("key = ?", "config").Limit(1).Find(&config).Error; err != nil {
		return nil, common.NewErrorf("Error reading config: %v", err)
	}
	if config.Id != 0 && config.Value != "" {
		var base map[string]interface{}
		if err := json.Unmarshal([]byte(config.Value), &base); err != nil {
			return nil, common.NewErrorf("Error reading config: %v", err)
		}
		var keys []string
		for _, path := range configHostOptions {
			if deletePath(base, path) {
				keys = append(keys, strings.Join(path, "."))
			}
		}
		if len(keys) > 0 {
			value, err := json.MarshalIndent(base, "", "  ")
			if err != nil {
				return nil, err
			}
			if err := tx.Model(&model.Setting{}).Where("id = ?", config.Id).Update("value", string(value)).Error; err != nil {
				return nil, err
			}
			note("config: " + strings.Join(keys, ", "))
		}
	}
	return removed, nil
}

// dropKeys deletes the named keys from a JSON object, at the top level or, with
// deep, at any depth (names compared case-insensitively, as sing-box decodes
// them). It returns the new JSON and the keys it removed.
func dropKeys(raw json.RawMessage, names []string, deep bool) (json.RawMessage, []string, error) {
	if len(raw) == 0 {
		return raw, nil, nil
	}
	var object map[string]interface{}
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, nil, err
	}
	var removed []string
	var walk func(map[string]interface{})
	walk = func(m map[string]interface{}) {
		for key, value := range m {
			matched := false
			for _, name := range names {
				if strings.EqualFold(key, name) {
					matched = true
					break
				}
			}
			if matched {
				delete(m, key)
				removed = append(removed, key)
				continue
			}
			if !deep {
				continue
			}
			switch v := value.(type) {
			case map[string]interface{}:
				walk(v)
			case []interface{}:
				for _, item := range v {
					if nested, ok := item.(map[string]interface{}); ok {
						walk(nested)
					}
				}
			}
		}
	}
	walk(object)
	if len(removed) == 0 {
		return raw, nil, nil
	}
	out, err := json.MarshalIndent(object, "", "  ")
	return out, removed, err
}

// deletePath removes the value at path from m and reports whether there was
// one. Keys are matched case-insensitively at every level, as sing-box reads
// them, and every spelling found is followed.
func deletePath(m map[string]interface{}, path []string) bool {
	found := false
	for key, value := range m {
		if !strings.EqualFold(key, path[0]) {
			continue
		}
		if len(path) == 1 {
			delete(m, key)
			found = true
		} else if next, ok := value.(map[string]interface{}); ok && deletePath(next, path[1:]) {
			found = true
		}
	}
	return found
}
