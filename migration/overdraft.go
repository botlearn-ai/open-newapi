package migration

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const overdraftVersion = "20261211_0005_integration_request_overdraft"

// Frozen V5 additions to integration_requests. Existing rows keep the hold mode
// (” and 0); only new overdraft requests write other values.
type integrationRequestOverdraftV5 struct {
	BillingMode string `gorm:"type:varchar(16);not null;default:''"`
	MaxInflight int    `gorm:"not null;default:0"`
}

func (integrationRequestOverdraftV5) TableName() string { return "integration_requests" }

var overdraftColumns = []string{"billing_mode", "max_inflight"}

func overdraftManifest(db *gorm.DB) ([]string, error) {
	trace := &schemaLogger{Interface: logger.Default.LogMode(logger.Silent)}
	dry := db.Session(&gorm.Session{DryRun: true, Logger: trace}).Migrator()
	for _, column := range overdraftColumns {
		if err := dry.AddColumn(&integrationRequestOverdraftV5{}, column); err != nil {
			return nil, err
		}
	}
	if len(trace.statements) != len(overdraftColumns) {
		return nil, fmt.Errorf("unexpected overdraft column manifest")
	}
	return trace.statements, nil
}

// Run owns the transaction/connection lock, including resumable MySQL DDL.
func applyOverdraft(db *gorm.DB) error {
	statements, err := overdraftManifest(db)
	if err != nil {
		return err
	}
	checksum := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(statements, ";"))))
	var history []ledgerRow
	if err := db.Table(ledgerTable).Where("version = ?", overdraftVersion).Find(&history).Error; err != nil {
		return err
	}
	if len(history) > 0 && history[0].Checksum != checksum {
		return fmt.Errorf("migration history does not match overdraft manifest")
	}
	if len(history) == 0 {
		for i, column := range overdraftColumns {
			if !db.Migrator().HasColumn(&integrationRequestOverdraftV5{}, column) {
				if err := db.Exec(statements[i]).Error; err != nil {
					return err
				}
			}
		}
	}
	if err := verifyColumns(db, map[string]map[string]columnSpec{
		"integration_requests": {
			"billing_mode": {kind: "string", length: 16, defaultValue: value("")},
			"max_inflight": {kind: "integer", defaultValue: value("0")},
		},
	}); err != nil {
		return err
	}
	if len(history) == 0 {
		return db.Exec("INSERT INTO "+ledgerTable+" (version, checksum, applied_at) VALUES (?, ?, ?)", overdraftVersion, checksum, time.Now().Unix()).Error
	}
	return nil
}
