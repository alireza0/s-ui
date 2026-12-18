package service

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

type OutboundService struct{}

func (o *OutboundService) GetAll() (*[]map[string]interface{}, error) {
	db := database.GetDB()
	outbounds := []*model.Outbound{}
	err := db.Model(model.Outbound{}).Scan(&outbounds).Error
	if err != nil {
		return nil, err
	}
	var data []map[string]interface{}
	for _, outbound := range outbounds {
		outData := map[string]interface{}{
			"id":   outbound.Id,
			"type": outbound.Type,
			"tag":  outbound.Tag,
		}
		if outbound.Options != nil {
			var restFields map[string]json.RawMessage
			if err := json.Unmarshal(outbound.Options, &restFields); err != nil {
				return nil, err
			}
			for k, v := range restFields {
				outData[k] = v
			}
		}
		data = append(data, outData)
	}
	return &data, nil
}

func (o *OutboundService) GetAllConfig(db *gorm.DB) ([]json.RawMessage, error) {
	var outboundsJson []json.RawMessage
	var outbounds []*model.Outbound
	err := db.Model(model.Outbound{}).Scan(&outbounds).Error
	if err != nil {
		return nil, err
	}
	for _, outbound := range outbounds {
		outboundJson, err := outbound.MarshalJSON()
		if err != nil {
			return nil, err
		}
		outboundsJson = append(outboundsJson, outboundJson)
	}
	return outboundsJson, nil
}

// maxServerPorts caps the total number of ports an outbound's server_ports may
// cover: 65536, i.e. every port that exists. The core does not store the
// ranges themselves. On creating the outbound, sing-box expands each range
// into a flat list with one element per port, and nothing stops a range from
// appearing many times. So the 8 bytes "1:65535," in a link or node from a
// provider turned into 128 KiB inside the core, and saving a link of roughly
// 128 KB was enough to make the whole panel die of memory exhaustion.
const maxServerPorts = 1 << 16

// checkServerPorts returns an error when the port ranges in options (written
// "from:to", where either side may be empty) cover more than maxServerPorts
// ports in total. An entry is never counted as less than one port, which
// limits the number of entries too.
func checkServerPorts(options json.RawMessage) error {
	// Every spelling of the key is checked on its own. sing-box matches field
	// names case-insensitively, so a big list under "Server_Ports" followed by
	// "server_ports": null used to reset the count here while the core still
	// built the big list.
	var fields map[string]json.RawMessage
	if json.Unmarshal(options, &fields) != nil {
		return nil
	}
	for key, value := range fields {
		if !strings.EqualFold(key, "server_ports") {
			continue
		}
		// A lone string is a valid single range, and any other shape is
		// turned down by the core before it gets as far as reading a port.
		var ranges []string
		_ = json.Unmarshal(value, &ranges)
		count := 0
		for _, portRange := range ranges {
			count++
			// same defaults as sing-box: an empty start is 0, an empty end 65535
			first, last, isRange := strings.Cut(portRange, ":")
			from, to := uint64(0), uint64(maxServerPorts-1)
			var errFrom, errTo error
			if first != "" {
				from, errFrom = strconv.ParseUint(first, 10, 16)
			}
			if last != "" {
				to, errTo = strconv.ParseUint(last, 10, 16)
			}
			if isRange && errFrom == nil && errTo == nil && to > from {
				count += int(to - from)
			}
			if count > maxServerPorts {
				return common.NewErrorf("server_ports add up to more than %d ports", maxServerPorts)
			}
		}
	}
	return nil
}

func (s *OutboundService) Save(tx *gorm.DB, act string, data json.RawMessage) error {
	var err error

	switch act {
	case "new", "edit":
		var outbound model.Outbound
		err = outbound.UnmarshalJSON(data)
		if err != nil {
			return err
		}
		if act == "new" {
			// "new" always adds a row. Save below writes to the row of a
			// non-zero id, so an id that came in with the data (a node of an
			// imported subscription can carry one) would pick the row itself.
			outbound.Id = 0
		}
		err = checkServerPorts(outbound.Options)
		if err != nil {
			return err
		}
		err = checkTagUnused(tx, model.Endpoint{}, "endpoint", outbound.Tag)
		if err != nil {
			return err
		}
		var oldTag string
		if act == "edit" {
			// An edit needs its row: tx.Save would insert a deleted outbound again
			err = tx.Model(model.Outbound{}).Select("tag").Where("id = ?", outbound.Id).First(&oldTag).Error
			if err != nil {
				return err
			}
			if oldTag != outbound.Tag {
				err = checkRouteReferences(tx, "outbound", oldTag)
				if err != nil {
					return err
				}
			}
		}

		if corePtr.IsRunning() {
			configData, err := outbound.MarshalJSON()
			if err != nil {
				return err
			}
			// The core replaces an edited outbound in a single step. Were it
			// removed first, a refusal of the new one would leave the core
			// without it, with the default on whichever outbound is then first.
			if act == "edit" {
				err = corePtr.ReplaceOutbound(oldTag, configData)
			}
			if act == "new" || err == os.ErrInvalid {
				// os.ErrInvalid: the core has no outbound with the old tag
				err = corePtr.AddOutbound(configData)
			}
			if err != nil {
				return err
			}
		}

		err = tx.Save(&outbound).Error
		if err != nil {
			return err
		}
	case "del":
		var tag string
		err = json.Unmarshal(data, &tag)
		if err != nil {
			return err
		}
		err = checkRouteReferences(tx, "outbound", tag)
		if err != nil {
			return err
		}
		if corePtr.IsRunning() {
			err = corePtr.RemoveOutbound(tag)
			if err != nil && err != os.ErrInvalid {
				return err
			}
		}
		err = tx.Where("tag = ?", tag).Delete(model.Outbound{}).Error
		if err != nil {
			return err
		}
	default:
		return common.NewErrorf("unknown action: %s", act)
	}
	return nil
}
