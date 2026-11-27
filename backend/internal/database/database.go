package database

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/reminder/backend/internal/config"
	"github.com/reminder/backend/internal/logger"
	"github.com/reminder/backend/internal/models"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

var DB *gorm.DB

// allModels 是建表所需的全部模型清单。
var allModels = []any{
	&models.User{},
	&models.Reminder{},
	&models.ReminderChannel{},
	&models.Channel{},
	&models.DeliveryLog{},
	&models.DeliveryAttempt{},
	&models.Token{},
	&models.TokenDefaultChannel{},
	&models.ConfirmToken{},
	&models.Config{},
	&models.AIAction{},
}

// AllModels 返回建表所需的全部模型。
func AllModels() []any {
	return append([]any(nil), allModels...)
}

func Init(cfg *config.Config) error {
	dir := filepath.Dir(cfg.DBPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create db dir: %w", err)
	}

	dsn := buildDSN(cfg.DBPath)
	db, err := gorm.Open(sqlite.Open(dsn), gormConfig())
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}

	// SQLite 写连接串行化，避免 "database is locked"，WAL 下读仍可并发
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("get sql.DB: %w", err)
	}
	sqlDB.SetMaxOpenConns(4)
	sqlDB.SetMaxIdleConns(2)

	if err := db.AutoMigrate(allModels...); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	if db.Migrator().HasColumn("channels", "enabled") {
		_ = db.Exec("ALTER TABLE `channels` DROP COLUMN `enabled`").Error
	}

	DB = db
	return ensureAdmin(cfg)
}

// gormConfig 返回统一使用的 GORM 配置：
//   - NowFunc 固定 UTC，与 models.Time 的归一化保持一致
//   - Logger 接到 slog：失败 SQL → Error，慢查询（> 500ms）→ Warn，普通 SQL 仅在 Debug 时以 Debug 输出
//   - RecordNotFound 不计错误：「查不到」是正常业务分支
//
// logger.Init 必须先于 database.Init 调用。
func gormConfig() *gorm.Config {
	return &gorm.Config{
		NowFunc: func() time.Time { return time.Now().UTC() },
		Logger:  newGormLogger(logger.Level()),
	}
}

// gormLogger 将 GORM 的 SQL 执行对齐到 slog：
//   - 普通 SQL 严格走 slog.LevelDebug，不污染 INFO；
//   - 慢查询（> slowThreshold）走 slog.LevelWarn；
//   - 失败 SQL 走 slog.LevelError；
//   - 自动压缩多余换行与制表符为紧凑单行。
type gormLogger struct {
	slowThreshold             time.Duration
	level                     gormlogger.LogLevel
	ignoreRecordNotFoundError bool
}

func newGormLogger(level slog.Level) gormlogger.Interface {
	return &gormLogger{
		slowThreshold:             500 * time.Millisecond,
		level:                     gormLogLevel(level),
		ignoreRecordNotFoundError: true,
	}
}

func (l *gormLogger) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	newLogger := *l
	newLogger.level = level
	return &newLogger
}

func (l *gormLogger) Info(ctx context.Context, msg string, data ...any) {
	if l.level >= gormlogger.Info {
		slog.Default().InfoContext(ctx, fmt.Sprintf(msg, data...))
	}
}

func (l *gormLogger) Warn(ctx context.Context, msg string, data ...any) {
	if l.level >= gormlogger.Warn {
		slog.Default().WarnContext(ctx, fmt.Sprintf(msg, data...))
	}
}

func (l *gormLogger) Error(ctx context.Context, msg string, data ...any) {
	if l.level >= gormlogger.Error {
		slog.Default().ErrorContext(ctx, fmt.Sprintf(msg, data...))
	}
}

func (l *gormLogger) Trace(ctx context.Context, begin time.Time, fc func() (sql string, rowsAffected int64), err error) {
	if l.level <= gormlogger.Silent {
		return
	}

	elapsed := time.Since(begin)
	sql, rows := fc()
	cleanSQL := strings.Join(strings.Fields(sql), " ")

	attrs := []slog.Attr{
		slog.Duration("elapsed", elapsed.Round(time.Microsecond)),
		slog.Int64("rows", rows),
		slog.String("sql", cleanSQL),
	}

	switch {
	case err != nil && (!l.ignoreRecordNotFoundError || !errors.Is(err, gorm.ErrRecordNotFound)):
		attrs = append(attrs, slog.String("error", err.Error()))
		slog.Default().LogAttrs(ctx, slog.LevelError, "SQL failed", attrs...)

	case l.slowThreshold != 0 && elapsed > l.slowThreshold:
		slog.Default().LogAttrs(ctx, slog.LevelWarn, "SQL slow", attrs...)

	case l.level >= gormlogger.Info:
		slog.Default().LogAttrs(ctx, slog.LevelDebug, "SQL executed", attrs...)
	}
}

// gormLogLevel 把 slog 级别映射成 GORM 的日志级别。
func gormLogLevel(level slog.Level) gormlogger.LogLevel {
	switch {
	case level <= slog.LevelDebug:
		return gormlogger.Info // Debug：打印全部 SQL
	case level <= slog.LevelInfo:
		return gormlogger.Warn // Info：只打印慢查询与错误
	default:
		return gormlogger.Error // Warn/Error：只打印失败 SQL
	}
}

// buildDSN 在 DB 路径上追加 SQLite 推荐的并发参数；路径里已带查询串时保留不动。
func buildDSN(path string) string {
	if strings.Contains(path, "?") {
		return path
	}
	q := url.Values{}
	q.Set("_journal_mode", "WAL")
	q.Set("_synchronous", "NORMAL")
	q.Set("_busy_timeout", "5000")
	return path + "?" + q.Encode()
}

func ensureAdmin(cfg *config.Config) error {
	var count int64
	if err := DB.Model(&models.User{}).Count(&count).Error; err != nil {
		return fmt.Errorf("count users: %w", err)
	}
	if count > 0 {
		return nil
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(cfg.AdminPassword), bcrypt.DefaultCost)
	if err != nil {
		return err
	}

	user := models.User{
		Username: cfg.AdminUsername,
		Password: string(hash),
	}
	return DB.Create(&user).Error
}
