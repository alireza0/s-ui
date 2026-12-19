package service

import (
	"encoding/json"
	"os"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

type EndpointService struct {
	WarpService
}

func (o *EndpointService) GetAll() (*[]map[string]interface{}, error) {
	db := database.GetDB()
	endpoints := []*model.Endpoint{}
	err := db.Model(model.Endpoint{}).Scan(&endpoints).Error
	if err != nil {
		return nil, err
	}
	var data []map[string]interface{}
	for _, endpoint := range endpoints {
		epData := map[string]interface{}{
			"id":   endpoint.Id,
			"type": endpoint.Type,
			"tag":  endpoint.Tag,
			"ext":  endpoint.Ext,
		}
		if endpoint.Options != nil {
			var restFields map[string]json.RawMessage
			if err := json.Unmarshal(endpoint.Options, &restFields); err != nil {
				return nil, err
			}
			for k, v := range restFields {
				epData[k] = v
			}
		}
		data = append(data, epData)
	}
	return &data, nil
}

func (o *EndpointService) GetAllConfig(db *gorm.DB) ([]json.RawMessage, error) {
	var endpointsJson []json.RawMessage
	var endpoints []*model.Endpoint
	err := db.Model(model.Endpoint{}).Find(&endpoints).Error
	if err != nil {
		return nil, err
	}
	for _, endpoint := range endpoints {
		endpointJson, err := endpoint.MarshalJSON()
		if err != nil {
			return nil, err
		}
		endpointsJson = append(endpointsJson, endpointJson)
	}
	return endpointsJson, nil
}

// heldByRoute reports whether the stored endpoint that an edit is about to
// change is one the route holds as an object (see routeReferences). A running
// core must not have such an endpoint swapped: whatever is registered under
// the tag afterwards is a different object, while the route keeps asking the
// one it resolved at start, which is closed by then. A closed endpoint prefers
// no destination, so a preferred_by rule silently stops matching and its
// traffic falls through to the rules below it. The edit is stored and the core
// restarted instead, the same as when the route itself is changed.
func (s *EndpointService) heldByRoute(tx *gorm.DB, data json.RawMessage) (bool, error) {
	var endpoint model.Endpoint
	err := endpoint.UnmarshalJSON(data)
	if err != nil {
		return false, err
	}
	var tag string
	err = tx.Model(model.Endpoint{}).Select("tag").Where("id = ?", endpoint.Id).Find(&tag).Error
	if err != nil || tag == "" {
		return false, err
	}
	_, held, err := routeReferences(tx, tag)
	return held, err
}

func (s *EndpointService) Save(tx *gorm.DB, act string, data json.RawMessage) error {
	var err error

	switch act {
	case "new", "edit":
		var endpoint model.Endpoint
		err = endpoint.UnmarshalJSON(data)
		if err != nil {
			return err
		}
		err = checkTagUnused(tx, model.Outbound{}, "outbound", endpoint.Tag)
		if err != nil {
			return err
		}
		var oldTag string
		if act == "edit" {
			// An edit needs its row: tx.Save would insert a deleted endpoint again
			err = tx.Model(model.Endpoint{}).Select("tag").Where("id = ?", endpoint.Id).First(&oldTag).Error
			if err != nil {
				return err
			}
			if oldTag != endpoint.Tag {
				err = checkRouteReferences(tx, "endpoint", oldTag)
				if err != nil {
					return err
				}
				// Rules match an endpoint that listens through their inbound selector.
				err = checkRuleSelectors(tx, "endpoint", "inbound", oldTag, endpoint.Tag)
				if err != nil {
					return err
				}
			}
		}
		if endpoint.Type == "warp" {
			if act == "new" {
				err = s.WarpService.RegisterWarp(&endpoint)
				if err != nil {
					return err
				}
			} else {
				var old_license string
				err = tx.Model(model.Endpoint{}).Select("json_extract(CAST(ext AS TEXT), '$.license_key')").Where("id = ?", endpoint.Id).Find(&old_license).Error
				if err != nil {
					return err
				}
				err = s.WarpService.SetWarpLicense(old_license, &endpoint)
				if err != nil {
					return err
				}
			}
		}

		held := false
		if act == "edit" {
			held, err = s.heldByRoute(tx, data)
			if err != nil {
				return err
			}
		}

		if corePtr.IsRunning() {
			configData, err := endpoint.MarshalJSON()
			if err != nil {
				return err
			}
			if act == "edit" && !held {
				err = corePtr.RemoveEndpoint(oldTag)
				if err != nil && err != os.ErrInvalid {
					return err
				}
			}
			if held {
				// Built and closed again, nothing more: the core is
				// restarted by ConfigService.Save once the edit is stored
				err = corePtr.CheckEndpoint(configData)
			} else {
				err = corePtr.AddEndpoint(configData)
			}
			if err != nil {
				return err
			}
		}

		err = tx.Save(&endpoint).Error
		if err != nil {
			return err
		}
	case "del":
		var tag string
		err = json.Unmarshal(data, &tag)
		if err != nil {
			return err
		}
		err = checkRouteReferences(tx, "endpoint", tag)
		if err != nil {
			return err
		}
		if corePtr.IsRunning() {
			err = corePtr.RemoveEndpoint(tag)
			if err != nil && err != os.ErrInvalid {
				return err
			}
		}
		err = tx.Where("tag = ?", tag).Delete(model.Endpoint{}).Error
		if err != nil {
			return err
		}
	default:
		return common.NewErrorf("unknown action: %s", act)
	}
	return nil
}
