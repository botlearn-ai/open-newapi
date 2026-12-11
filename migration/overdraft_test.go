package migration

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOverdraftMigrationUpgradesDeployedManifestAndKeepsRows(t *testing.T) {
	databases(t, func(t *testing.T, db *gorm.DB) {
		baseline(t, db)
		require.NoError(t, Run(context.Background(), db))
		// Simulate the deployed V1-V4 schema: drop the new columns and their ledger row.
		require.NoError(t, db.Exec("DELETE FROM "+ledgerTable+" WHERE version = ?", overdraftVersion).Error)
		for _, column := range overdraftColumns {
			require.NoError(t, dropColumn(db, column))
		}
		require.NoError(t, db.Exec(`INSERT INTO integration_requests
			(account_id, request_key, path, body_sha256, max_quota, quota_per_usd, state, provider_request_id, created_time)
			VALUES (1, 'existing', '/v1/chat/completions', ?, 100, 500000, 'settled', '', 1)`,
			"0000000000000000000000000000000000000000000000000000000000000000").Error)

		require.NoError(t, Run(context.Background(), db))
		require.NoError(t, Run(context.Background(), db), "rerun is a no-op")
		var row struct {
			BillingMode string
			MaxInflight int
			MaxQuota    int
		}
		require.NoError(t, db.Table("integration_requests").Where("request_key = ?", "existing").
			Select("billing_mode, max_inflight, max_quota").Scan(&row).Error)
		require.Equal(t, "", row.BillingMode)
		require.Equal(t, 0, row.MaxInflight)
		require.Equal(t, 100, row.MaxQuota)
		var versions int64
		require.NoError(t, db.Table(ledgerTable).Where("version = ?", overdraftVersion).Count(&versions).Error)
		require.EqualValues(t, 1, versions)
	})
}

func TestOverdraftMigrationResumesAndRejectsDrift(t *testing.T) {
	for _, scenario := range []string{"partial", "checksum", "column"} {
		t.Run(scenario, func(t *testing.T) {
			databases(t, func(t *testing.T, db *gorm.DB) {
				baseline(t, db)
				require.NoError(t, Run(context.Background(), db))
				switch scenario {
				case "partial":
					require.NoError(t, db.Exec("DELETE FROM "+ledgerTable+" WHERE version = ?", overdraftVersion).Error)
					require.NoError(t, dropColumn(db, "max_inflight"))
					require.NoError(t, Run(context.Background(), db))
					require.True(t, db.Migrator().HasColumn(&integrationRequestOverdraftV5{}, "max_inflight"))
				case "checksum":
					require.NoError(t, db.Exec("UPDATE "+ledgerTable+" SET checksum = 'changed' WHERE version = ?", overdraftVersion).Error)
					require.ErrorContains(t, Run(context.Background(), db), "history does not match")
				case "column":
					require.NoError(t, dropColumn(db, "billing_mode"))
					require.ErrorContains(t, Run(context.Background(), db), "required columns missing")
				}
			})
		})
	}
}

// GORM's SQLite DropColumn rebuilds the table and loses its indexes.
func dropColumn(db *gorm.DB, column string) error {
	return db.Exec("ALTER TABLE integration_requests DROP COLUMN " + column).Error
}
