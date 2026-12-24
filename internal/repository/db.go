package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	mysqlDriver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var ErrNotFound = errors.New("not found")

type Repository struct{ db *gorm.DB }

func envPositiveInt(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func Open(databaseURL string) (*Repository, error) {
	var dialector gorm.Dialector
	isSQLite := false
	isSQLiteMemory := false
	switch {
	case strings.HasPrefix(databaseURL, "postgresql://"), strings.HasPrefix(databaseURL, "postgres://"):
		dialector = postgres.Open(databaseURL)
	case strings.HasPrefix(databaseURL, "mysql://"):
		dsn, err := mysqlDSN(databaseURL)
		if err != nil {
			return nil, err
		}
		dialector = mysql.Open(dsn)
	case strings.HasPrefix(databaseURL, "sqlite:///"):
		isSQLite = true
		path := strings.TrimPrefix(databaseURL, "sqlite:///")
		if path == ":memory:" {
			isSQLiteMemory = true
		} else {
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				return nil, err
			}
		}
		// 连接级 PRAGMA 必须写进连接串，保证连接池里每个连接都生效；单连接页缓存收紧至 8 MiB 控制内存上限
		dialector = sqlite.Open(path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-8000)&_pragma=temp_store(MEMORY)")
	default:
		return nil, fmt.Errorf("不支持的数据库地址: %s", databaseURL)
	}
	db, err := gorm.Open(dialector)
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetConnMaxLifetime(time.Hour)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	if !isSQLite {
		maxOpen := envPositiveInt("DB_MAX_OPEN_CONNS", 100)
		maxIdle := envPositiveInt("DB_MAX_IDLE_CONNS", 32)
		if maxIdle > maxOpen {
			maxIdle = maxOpen
		}
		sqlDB.SetMaxOpenConns(maxOpen)
		sqlDB.SetMaxIdleConns(maxIdle)
	} else if isSQLiteMemory {
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
	} else {
		// SQLite 独立读取 SQLITE_MAX_OPEN_CONNS（默认 8、硬上限 16），避免误用 Postgres 的 DB_MAX_OPEN_CONNS=100 导致页缓存内存膨胀
		maxOpen := min(envPositiveInt("SQLITE_MAX_OPEN_CONNS", 8), 16)
		maxIdle := min(envPositiveInt("SQLITE_MAX_IDLE_CONNS", 4), maxOpen)
		sqlDB.SetMaxOpenConns(maxOpen)
		sqlDB.SetMaxIdleConns(maxIdle)
	}
	models := []any{&Account{}, &APIKey{}, &Conversation{}, &File{}, &Log{}, &Task{}, &TaskResult{}, &CPA{}, &Sub{}}
	if db.Dialector.Name() == "sqlite" {
		err = migrateSQLite(db, models)
	} else {
		err = db.AutoMigrate(models...)
	}
	if err != nil {
		return nil, err
	}
	return &Repository{db: db}, nil
}

func migrateSQLite(db *gorm.DB, models []any) error {
	migrator := db.Migrator()
	for _, model := range models {
		if !migrator.HasTable(model) {
			if err := migrator.CreateTable(model); err != nil {
				return err
			}
			continue
		}
		statement := &gorm.Statement{DB: db}
		if err := statement.Parse(model); err != nil {
			return err
		}
		for _, field := range statement.Schema.Fields {
			if field.IgnoreMigration || field.DBName == "" || migrator.HasColumn(model, field.DBName) {
				continue
			}
			if err := migrator.AddColumn(model, field.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

func mysqlDSN(databaseURL string) (string, error) {
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		return "", err
	}
	password, _ := parsed.User.Password()
	config := mysqlDriver.Config{User: parsed.User.Username(), Passwd: password, Net: "tcp", Addr: parsed.Host, DBName: strings.TrimPrefix(parsed.Path, "/"), Params: map[string]string{}, ParseTime: true, Loc: time.UTC}
	for key, values := range parsed.Query() {
		if len(values) > 0 {
			config.Params[key] = values[len(values)-1]
		}
	}
	return config.FormatDSN(), nil
}

func (r *Repository) Ping(ctx context.Context) error {
	sqlDB, err := r.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.PingContext(ctx)
}

func (r *Repository) PoolStats() sql.DBStats {
	sqlDB, err := r.db.DB()
	if err != nil {
		return sql.DBStats{}
	}
	return sqlDB.Stats()
}

func (r *Repository) Close() error {
	db, err := r.db.DB()
	if err != nil {
		return err
	}
	return db.Close()
}
