package service

import (
	"encoding/json"
	"os"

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
