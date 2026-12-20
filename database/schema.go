package database

import (
	"reflect"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// table ties a model to the code that copies its rows. The list used to be
// written out twice, in InitDB and in GetDb, and drifted: Service and Tokens
// were migrated but never backed up.
type table struct {
	// name is what the backup endpoint's exclude parameter matches on.
	name  string
	model any
	// copyRows moves every row of this table from src to dst. A table that is
	// migrated but kept out of backups has none: it is nil.
	copyRows func(src, dst *gorm.DB) error
}

// schema is the whole database: adding a model here migrates it and backs it up.
func schema() []table {
	return []table{
		{"settings", &model.Setting{}, copyRows[model.Setting]},
		{"tls", &model.Tls{}, copyRows[model.Tls]},
		{"inbounds", &model.Inbound{}, copyRows[model.Inbound]},
		{"outbounds", &model.Outbound{}, copyRows[model.Outbound]},
		{"services", &model.Service{}, copyRows[model.Service]},
		{"endpoints", &model.Endpoint{}, copyRows[model.Endpoint]},
		{"route_rules", &model.RouteRule{}, copyRows[model.RouteRule]},
		{"dns_servers", &model.DnsServer{}, copyRows[model.DnsServer]},
		{"dns_rules", &model.DnsRule{}, copyRows[model.DnsRule]},
		{"users", &model.User{}, copyRows[model.User]},
		{"tokens", &model.Tokens{}, copyRows[model.Tokens]},
		{"stats", &model.Stats{}, copyRows[model.Stats]},
		{"clients", &model.Client{}, copyRows[model.Client]},
		{"changes", &model.Changes{}, copyRows[model.Changes]},
		// Who is signed in to this panel right now is not configuration. A
		// backup leaves it out, and a restore carries the live rows over
		// instead (see importDB).
		{"sessions", &model.Session{}, nil},
	}
}

// schemaModels returns the models in schema order, for AutoMigrate.
func schemaModels() []any {
	tables := schema()
	models := make([]any, 0, len(tables))
	for _, t := range tables {
		models = append(models, t.model)
	}
	return models
}

func copyRows[T any](src, dst *gorm.DB) error {
	var rows []T
	if err := src.Model(new(T)).Scan(&rows).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	// The rows go in as column values rather than as structs. Handed a struct,
	// Create cannot tell a zero value from a field nobody set and writes the
	// column default instead, so a disabled inbound (enable false, default
	// true) was enabled in every backup and a restore brought it back up.
	stmt := &gorm.Statement{DB: dst}
	if err := stmt.Parse(new(T)); err != nil {
		return err
	}
	values := make([]map[string]any, len(rows))
	for i := range rows {
		row := reflect.ValueOf(&rows[i]).Elem()
		values[i] = make(map[string]any, len(stmt.Schema.DBNames))
		for _, column := range stmt.Schema.DBNames {
			values[i][column], _ = stmt.Schema.FieldsByDBName[column].ValueOf(dst.Statement.Context, row)
		}
	}
	return dst.Table(stmt.Schema.Table).Create(values).Error
}
