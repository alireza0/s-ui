package model

import "encoding/json"

// RouteRule is one entry of route.rules. sing-box reads the rules in order and
// the first that matches decides, so Position is what the generated config
// lists them by. Name is the panel's own label and never reaches the core:
// sing-box has no field for it and refuses a rule with a key it does not know.
// Enable is the panel's own as well: a rule that is off keeps its place in the
// list and is left out of the generated config.
type RouteRule struct {
	Id       uint            `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Name     string          `json:"name" form:"name"`
	Enable   bool            `json:"enable" form:"enable" gorm:"not null;default:true"`
	Position int             `json:"-" form:"-" gorm:"index;not null;default:0"`
	Rule     json.RawMessage `json:"rule" form:"rule"`
}

// DnsRule is one entry of dns.rules, kept the way RouteRule keeps route rules.
type DnsRule struct {
	Id       uint            `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Name     string          `json:"name" form:"name"`
	Enable   bool            `json:"enable" form:"enable" gorm:"not null;default:true"`
	Position int             `json:"-" form:"-" gorm:"index;not null;default:0"`
	Rule     json.RawMessage `json:"rule" form:"rule"`
}

// DnsServer is one entry of dns.servers. Like an outbound it is a typed object
// other parts of the config name by its tag, and it is stored the same way:
// the fixed fields in columns and the rest of the object in Options.
type DnsServer struct {
	Id      uint            `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Type    string          `json:"type" form:"type"`
	Tag     string          `json:"tag" form:"tag" gorm:"unique"`
	Options json.RawMessage `json:"-" form:"-"`
}

func (d *DnsServer) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if val, exists := raw["id"]; exists {
		var id float64
		if err := json.Unmarshal(val, &id); err == nil && id > 0 {
			d.Id = uint(id)
		}
	}
	delete(raw, "id")
	_ = json.Unmarshal(raw["type"], &d.Type)
	delete(raw, "type")
	_ = json.Unmarshal(raw["tag"], &d.Tag)
	delete(raw, "tag")
	options, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	d.Options = options
	return nil
}

// MarshalJSON gives the server as sing-box reads it, without the id.
func (d DnsServer) MarshalJSON() ([]byte, error) {
	combined, err := d.fields()
	if err != nil {
		return nil, err
	}
	return json.Marshal(combined)
}

// MarshalFull gives the server as the panel edits it, id included.
func (d DnsServer) MarshalFull() (map[string]json.RawMessage, error) {
	combined, err := d.fields()
	if err != nil {
		return nil, err
	}
	combined["id"], _ = json.Marshal(d.Id)
	return combined, nil
}

func (d DnsServer) fields() (map[string]json.RawMessage, error) {
	combined := make(map[string]json.RawMessage)
	if len(d.Options) > 0 {
		if err := json.Unmarshal(d.Options, &combined); err != nil {
			return nil, err
		}
	}
	if combined == nil {
		combined = make(map[string]json.RawMessage)
	}
	combined["type"], _ = json.Marshal(d.Type)
	combined["tag"], _ = json.Marshal(d.Tag)
	return combined, nil
}
