package model

import (
	"os"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestNexoraArchiveDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(":memory:")
			case "mysql":
				if os.Getenv("TEST_MYSQL_DSN") == "" {
					t.Skip("TEST_MYSQL_DSN is not configured")
				}
				driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
			case "postgres":
				if os.Getenv("TEST_POSTGRES_DSN") == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured")
				}
				driver = postgres.Open(os.Getenv("TEST_POSTGRES_DSN"))
			}
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "nx_archive_test_"}})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			old := DB
			DB = db
			t.Cleanup(func() {
				DB = old
				assert.NoError(t, db.Migrator().DropTable(&NexoraArchive{}, &Task{}))
				assert.NoError(t, sqlDB.Close())
			})
			require.NoError(t, db.AutoMigrate(&Task{}))
			task := Task{TaskID: "task_Ab", UserId: 8, ChannelId: 3, Status: TaskStatusSuccess}
			require.NoError(t, db.Create(&task).Error)
			require.NoError(t, db.AutoMigrate(&NexoraArchive{}))

			ctx := t.Context()
			first := NexoraArchive{TaskRowID: task.ID, TaskID: task.TaskID, UserID: 8, ChannelID: 3, InputKey: "a/input.json"}
			require.NoError(t, CreateNexoraArchive(ctx, &first))
			require.Positive(t, first.ID)
			other := NexoraArchive{TaskRowID: task.ID + 1, TaskID: "task_B", UserID: 8, ChannelID: 3, InputKey: "b/input.json"}
			require.NoError(t, CreateNexoraArchive(ctx, &other))
			items, err := PendingNexoraArchives(ctx, 100, 1)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, first.ID, items[0].ID)
			saved, err := NexoraArchiveTask(ctx, items[0])
			require.NoError(t, err)
			require.NotNil(t, saved)
			assert.Equal(t, task.TaskID, saved.TaskID)
			for _, mismatch := range []NexoraArchive{
				{TaskRowID: task.ID, TaskID: "task_ab", UserID: 8, ChannelID: 3},
				{TaskRowID: task.ID, TaskID: task.TaskID, UserID: 7, ChannelID: 3},
				{TaskRowID: task.ID, TaskID: task.TaskID, UserID: 8, ChannelID: 1},
				other,
			} {
				missing, err := NexoraArchiveTask(ctx, mismatch)
				require.NoError(t, err)
				assert.Nil(t, missing)
			}

			// A restart, duplicate handoff and stale worker must all preserve the retry.
			require.NoError(t, UpdateNexoraArchive(ctx, first, NexoraArchivePending, 1, 110, "fetch_failed"))
			require.NoError(t, db.AutoMigrate(&NexoraArchive{}))
			duplicate := first
			duplicate.ID, duplicate.InputKey = 0, "unexpected"
			require.NoError(t, CreateNexoraArchive(ctx, &duplicate))
			require.NoError(t, UpdateNexoraArchive(ctx, first, NexoraArchiveFailed, 1, 0, "stale"))
			items, err = PendingNexoraArchives(ctx, 109, 10)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, other.ID, items[0].ID)
			items, err = PendingNexoraArchives(ctx, 110, 10)
			require.NoError(t, err)
			require.Len(t, items, 2)
			retry := items[1]
			assert.Equal(t, first.ID, retry.ID)
			assert.Equal(t, first.InputKey, retry.InputKey)
			assert.Equal(t, 1, retry.Attempts)
			assert.Equal(t, "fetch_failed", retry.LastError)

			require.NoError(t, UpdateNexoraArchive(ctx, retry, NexoraArchiveComplete, 1, 0, ""))
			require.NoError(t, UpdateNexoraArchive(ctx, other, NexoraArchiveSkipped, 0, 0, "missing_task"))
			require.NoError(t, UpdateNexoraArchive(ctx, other, NexoraArchivePending, 0, 0, "stale"))
			require.NoError(t, CreateNexoraArchive(ctx, &duplicate))
			items, err = PendingNexoraArchives(ctx, 999, 10)
			require.NoError(t, err)
			assert.Empty(t, items)
			var complete NexoraArchive
			require.NoError(t, db.First(&complete, first.ID).Error)
			assert.Equal(t, NexoraArchiveComplete, complete.Status)
			assert.Empty(t, complete.LastError)
			assert.Zero(t, complete.NextAttempt)
		})
	}
}
