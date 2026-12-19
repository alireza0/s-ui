package migration

import (
	"encoding/json"
	"fmt"

	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// apiSecretLength is the length of the secret that saving an api service
// without one generates.
const apiSecretLength = 32

// to1_6_12 gives a random secret to every stored api service that has none,
// which is what saving such a service does from now on, and drops the services
// of types sing-box has removed. Without a secret
// sing-box authenticates no call on the service, and the connections it lists
// carry each client's name, which is that client's subscription id.
func to1_6_12(tx *gorm.DB) error {
	if !tx.Migrator().HasTable("services") {
		return nil
	}
	changed, err := addAPIServiceSecrets(tx)
	if err != nil {
		return err
	}
	if changed > 0 {
		fmt.Printf("api: generated a secret for %d api service(s) that had none\n", changed)
	}
	return dropRemovedServices(tx)
}

// removedServiceTypes are the service types sing-box no longer has: the CCM
// and OCM services went in 1.14.10. A stored one would keep the core from
// starting at all, since sing-box refuses a config with a type it does not know.
var removedServiceTypes = []string{"ccm", "ocm"}

func dropRemovedServices(tx *gorm.DB) error {
	res := tx.Exec("DELETE FROM services WHERE type IN ?", removedServiceTypes)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		fmt.Printf("services: removed %d ccm/ocm service(s), which sing-box no longer supports\n", res.RowsAffected)
	}
	return nil
}

type serviceRow struct {
	Id      uint
	Tag     string
	Options json.RawMessage
}

func addAPIServiceSecrets(tx *gorm.DB) (int, error) {
	var services []serviceRow
	if err := tx.Raw("SELECT id, tag, options FROM services WHERE type = ?", "api").Scan(&services).Error; err != nil {
		return 0, err
	}

	changed := 0
	for _, srv := range services {
		options := map[string]json.RawMessage{}
		if len(srv.Options) > 0 {
			if err := json.Unmarshal(srv.Options, &options); err != nil {
				// One unreadable row must not stop the rest. sing-box
				// cannot load these options either, so the service is
				// not running.
				fmt.Printf("api: skipping service %q, cannot parse options: %v\n", srv.Tag, err)
				continue
			}
		}
		var secret string
		if raw, exists := options["secret"]; exists {
			_ = json.Unmarshal(raw, &secret)
		}
		if secret != "" {
			continue
		}

		generated, err := json.Marshal(common.Random(apiSecretLength))
		if err != nil {
			return 0, err
		}
		options["secret"] = generated

		encoded, err := json.MarshalIndent(options, "", "  ")
		if err != nil {
			return 0, err
		}
		// Passed as bytes and not as a string: the column is a BLOB, and
		// the panel cannot scan a TEXT value back into the model.
		if err := tx.Exec("UPDATE services SET options = ? WHERE id = ?", encoded, srv.Id).Error; err != nil {
			return 0, err
		}
		changed++
	}
	return changed, nil
}
