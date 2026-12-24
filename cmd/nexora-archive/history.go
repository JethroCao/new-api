package main

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var (
	historyID             = regexp.MustCompile(`^[A-Za-z0-9_-]{1,191}$`)
	errHistoryOpen        = errors.New("cannot open the read-only history database")
	errHistoryLookup      = errors.New("cannot query the history database")
	errHistoryUnavailable = errors.New("historical task unavailable")
)

// openHistory uses only the explicitly supplied, SELECT-only connection.
// Gateway startup would migrate the schema and install process-wide DB state.
func openHistory(dsn string) (*gorm.DB, error) {
	var driver gorm.Dialector
	switch {
	case strings.HasPrefix(dsn, "file:"):
		u, err := url.Parse(dsn)
		if err != nil || u.Host != "" || u.User != nil || !filepath.IsAbs(u.Path) || u.Fragment != "" {
			return nil, errHistoryOpen
		}
		// Discard arbitrary driver pragmas and force an existing file.
		u.RawQuery = "mode=ro&_pragma=query_only(1)"
		driver = sqlite.Open(u.String())
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		u, err := url.Parse(dsn)
		if err != nil || u.Hostname() == "" || u.User.Username() == "" || len(u.Path) < 2 || u.Fragment != "" {
			return nil, errHistoryOpen
		}
		options := u.Query()
		options.Set("default_transaction_read_only", "on")
		u.RawQuery = options.Encode()
		driver = postgres.New(postgres.Config{DSN: u.String(), PreferSimpleProtocol: true})
	default:
		cfg, err := mysqldriver.ParseDSN(dsn)
		if err != nil || cfg.User == "" || cfg.DBName == "" || cfg.MultiStatements || cfg.AllowAllFiles {
			return nil, errHistoryOpen
		}
		// Unknown MySQL DSN parameters are run as SET expressions at connect.
		for k, v := range cfg.Params {
			if k != "charset" || (v != "utf8mb4" && v != "utf8") {
				return nil, errHistoryOpen
			}
		}
		driver = mysql.New(mysql.Config{DSNConfig: cfg, SkipInitializeWithVersion: true})
	}
	db, err := gorm.Open(driver, &gorm.Config{Logger: logger.Discard, DisableAutomaticPing: true})
	if err != nil {
		return nil, errHistoryOpen
	}
	pool, err := db.DB()
	if err != nil {
		return nil, errHistoryOpen
	}
	pool.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()
		return nil, errHistoryOpen
	}
	return db, nil
}

func lookupHistory(ctx context.Context, db *gorm.DB, userID int, taskID string) (*model.Task, error) {
	if db == nil || userID <= 0 || !historyID.MatchString(taskID) {
		return nil, errHistoryUnavailable
	}
	tx := db.WithContext(ctx).Begin(&sql.TxOptions{ReadOnly: true})
	if tx.Error != nil {
		return nil, errHistoryLookup
	}
	defer tx.Rollback()

	// Legacy OSS keys have no owner component. Require global uniqueness
	// in the same statement that reads the owner's record.
	count := db.Model(&model.Task{}).Select("COUNT(*)").Where("task_id = ?", taskID)
	var task model.Task
	err := tx.Select("id", "user_id", "task_id", "channel_id", "status", "platform", "action",
		"properties", "submit_time", "finish_time", "created_at", "data", "private_data").
		Where("user_id = ? AND task_id = ? AND (?) = 1", userID, taskID, count).
		Take(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errHistoryUnavailable
	}
	if err != nil {
		return nil, errHistoryLookup
	}
	// Some database collations compare IDs case-insensitively.
	if task.TaskID != taskID || task.UserId != userID || task.Status != model.TaskStatusSuccess || !task.ResultRetrievable() {
		return nil, errHistoryUnavailable
	}
	upstream := task.PrivateData.UpstreamTaskID
	task.PrivateData = model.TaskPrivateData{}
	if historyID.MatchString(upstream) {
		task.PrivateData.UpstreamTaskID = upstream
	}
	return &task, nil
}
