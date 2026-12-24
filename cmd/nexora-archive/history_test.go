package main

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestHistoryRequiresExplicitDatabase(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.db")
	for _, dsn := range []string{"", "local", "file::memory:", "file:" + missing + "?mode=rwc", "postgres://name:hide-me@/db", "name:hide-me@tcp(localhost:3306)/db?multiStatements=true"} {
		db, err := openHistory(dsn)
		assert.Nil(t, db)
		assert.ErrorIs(t, err, errHistoryOpen)
	}
	assert.NoFileExists(t, missing)
}

// The fixture account and the SELECT-only CLI account use a dedicated empty
// database. Do not use the normal gateway test database or an existing tasks table.
func TestHistoryDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			var dsn string
			if dialect == "sqlite" {
				path := filepath.Join(t.TempDir(), "history test.db")
				driver = sqlite.Open(path)
				dsn = (&url.URL{Scheme: "file", Path: path}).String()
			} else {
				prefix := "TEST_NEXORA_HISTORY_" + strings.ToUpper(dialect)
				fixture := os.Getenv(prefix + "_FIXTURE_DSN")
				dsn = os.Getenv(prefix + "_DSN")
				if fixture == "" || dsn == "" {
					t.Skip("dedicated history fixture and reader DSNs are not configured")
				}
				if dialect == "mysql" {
					driver = mysql.Open(fixture)
				} else {
					driver = postgres.Open(fixture)
				}
			}
			writer, err := gorm.Open(driver, &gorm.Config{Logger: logger.Discard})
			require.NoError(t, err)
			fixtureDB, err := writer.DB()
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, fixtureDB.Close()) })
			require.False(t, writer.Migrator().HasTable(&model.Task{}), "history fixture requires an empty database")
			require.NoError(t, writer.Migrator().CreateTable(&model.Task{}))
			t.Cleanup(func() { assert.NoError(t, writer.Migrator().DropTable(&model.Task{})) })
			original := model.Task{
				TaskID: "task_Ab", UserId: 17, ChannelId: 3, Status: model.TaskStatusSuccess,
				SubmitTime: 100, FinishTime: 110, Platform: "dreamina-cli", Action: "video",
				Properties:  model.Properties{OriginModelName: "video-model"},
				PrivateData: model.TaskPrivateData{UpstreamTaskID: "2587ca9e-f7db-40cc-84cf-d25b331190ff", Key: "private", ResultURL: "https://example.invalid/private"},
			}
			original.SetData(map[string]string{"result": "ok"})
			require.NoError(t, writer.Create(&original).Error)
			others := []model.Task{
				{TaskID: "task_bad", UserId: 17, Status: model.TaskStatusFailure},
				{TaskID: "task_wait", UserId: 17, Status: model.TaskStatusInProgress},
				{TaskID: "task_lost", UserId: 17, Status: model.TaskStatusSuccess, PrivateData: model.TaskPrivateData{ResultDiscarded: true}},
				{TaskID: "task_dup", UserId: 17, Status: model.TaskStatusSuccess},
				{TaskID: "task_dup", UserId: 17, Status: model.TaskStatusFailure},
				{TaskID: "task_shared", UserId: 17, Status: model.TaskStatusSuccess},
				{TaskID: "task_shared", UserId: 18, Status: model.TaskStatusSuccess},
				{TaskID: "task_unsafe", UserId: 17, Status: model.TaskStatusSuccess, PrivateData: model.TaskPrivateData{UpstreamTaskID: "../private?token=secret"}},
			}
			require.NoError(t, writer.Create(&others).Error)
			reader, err := openHistory(dsn)
			require.NoError(t, err)
			pool, err := reader.DB()
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, pool.Close()) })
			versionQuery := "SELECT version()"
			if dialect == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, pool.QueryRow(versionQuery).Scan(&version))
			t.Logf("database version: %s", version)
			// The fixture has no matching rows even if an overly broad role is supplied.
			assert.Error(t, reader.Model(&model.Task{}).Where("1 = 0").UpdateColumn("action", "invalid").Error)
			got, err := lookupHistory(t.Context(), reader, 17, "task_Ab")
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, original.ID, got.ID)
			assert.Equal(t, original.Properties, got.Properties)
			assert.Equal(t, original.Platform, got.Platform)
			assert.Equal(t, original.FinishTime, got.FinishTime)
			assert.JSONEq(t, string(original.Data), string(got.Data))
			assert.Equal(t, model.TaskPrivateData{UpstreamTaskID: original.PrivateData.UpstreamTaskID}, got.PrivateData)
			got, err = lookupHistory(t.Context(), reader, 17, "task_unsafe")
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Empty(t, got.PrivateData)
			for _, id := range []string{"task_ab", "task_missing", "task_bad", "task_wait", "task_lost", "task_dup", "task_shared", "../path"} {
				got, err = lookupHistory(t.Context(), reader, 17, id)
				assert.Nil(t, got)
				assert.ErrorIs(t, err, errHistoryUnavailable)
			}
			got, err = lookupHistory(t.Context(), reader, 18, "task_Ab")
			assert.Nil(t, got)
			assert.ErrorIs(t, err, errHistoryUnavailable)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			got, err = lookupHistory(ctx, reader, 17, "task_Ab")
			assert.Nil(t, got)
			assert.ErrorIs(t, err, errHistoryLookup)
		})
	}
}
