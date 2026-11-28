package repository

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"claude2api/internal/config"

	"github.com/glebarez/sqlite"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var (
	db                   *gorm.DB
	closeDB              func() error
	databaseOwnerLost    <-chan struct{}
	errPostgresOwnerLost = errors.New("PostgreSQL 网关独占锁已失效，必须重新启动后才能继续使用数据库")
)

func databaseModels() []any {
	return []any{&EgressProxy{}, &Account{}, &APIKey{}, &APILog{}, &UsageRecord{}, &ConversationSession{}, &SessionEvent{}, &SessionVersion{}, &SessionNode{}, &SessionTurn{}}
}

func CloseDB() error {
	if closeDB == nil {
		return nil
	}
	close := closeDB
	db, closeDB, databaseOwnerLost = nil, nil, nil
	return close()
}

func DatabaseDriver() string {
	return db.Dialector.Name()
}

// DatabaseOwnerLost 在 PostgreSQL 独占连接失效时关闭；SQLite 不需要这个信号。
func DatabaseOwnerLost() <-chan struct{} {
	return databaseOwnerLost
}

// InitDB 初始化数据库。
func InitDB() error {
	if err := os.MkdirAll(config.DataDir(), 0o755); err != nil {
		return fmt.Errorf("创建数据目录失败: %w", err)
	}
	if _, configured := os.LookupEnv("CLAUDE2API_DATABASE_URL"); configured || os.Getenv("CLAUDE2API_DATABASE_PASSWORD_FILE") != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		conn, close, lost, err := openPostgres(ctx)
		if err != nil {
			return err
		}
		ctx, stop := postgresOwnerContext(ctx, lost)
		defer stop()
		if err = requireLegacyImport(ctx, conn, config.DBPath()); err == nil {
			err = migratePostgresSchema(ctx, conn)
		}
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		if err != nil {
			_ = close()
			return err
		}
		db, closeDB, databaseOwnerLost = conn, close, lost
		return nil
	}
	return initSQLite()
}

func initSQLite() error {
	dsn := config.DBPath() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	conn, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return fmt.Errorf("打开数据库失败: %w", err)
	}
	pool, err := conn.DB()
	if err != nil {
		return err
	}
	// SQLite 保留原来的单连接行为，仅用于本地兼容与回退。
	pool.SetMaxOpenConns(1)
	if err := conn.AutoMigrate(databaseModels()...); err != nil {
		_ = pool.Close()
		return fmt.Errorf("建表失败: %w", err)
	}
	db, closeDB = conn, pool.Close
	return nil
}

func openPostgres(ctx context.Context) (*gorm.DB, func() error, <-chan struct{}, error) {
	dsn := strings.TrimSpace(os.Getenv("CLAUDE2API_DATABASE_URL"))
	if !strings.HasPrefix(dsn, "postgresql://") && !strings.HasPrefix(dsn, "postgres://") {
		return nil, nil, nil, errors.New("请通过 CLAUDE2API_DATABASE_URL 设置 PostgreSQL 连接地址")
	}
	settings, err := pgx.ParseConfig(dsn)
	if err != nil || settings.Database == "" {
		return nil, nil, nil, errors.New("PostgreSQL 连接地址格式需要检查，请指定数据库名称")
	}
	if path := strings.TrimSpace(os.Getenv("CLAUDE2API_DATABASE_PASSWORD_FILE")); path != "" {
		secret, err := os.ReadFile(path)
		password := strings.TrimRight(string(secret), "\r\n")
		if err != nil || password == "" {
			return nil, nil, nil, errors.New("无法读取 PostgreSQL 密码文件或密码为空")
		}
		settings.Password = password
	}
	settings.RuntimeParams["timezone"] = "UTC"
	if settings.ConnectTimeout <= 0 {
		settings.ConnectTimeout = 8 * time.Second
	}
	owner, err := pgx.ConnectConfig(ctx, settings)
	if err != nil {
		return nil, nil, nil, errors.New("无法连接 PostgreSQL，请检查服务地址、登录凭据和 TLS 设置")
	}
	closeOwner := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return owner.Close(ctx)
	}
	if err := lockPostgresGateway(ctx, owner); err != nil {
		_ = closeOwner()
		return nil, nil, nil, err
	}

	monitorCtx, stopMonitor := context.WithCancel(context.Background())
	lost := make(chan struct{})
	var ownerMu sync.Mutex
	ownerAvailable := func() bool {
		select {
		case <-lost:
			return false
		default:
			return monitorCtx.Err() == nil
		}
	}
	// 只探测持锁的原始物理连接，绝不在重连中为仍有在途请求的网关重新获取锁。
	verifyOwner := func() error {
		ownerMu.Lock()
		defer ownerMu.Unlock()
		if !ownerAvailable() {
			return errPostgresOwnerLost
		}
		ctx, cancel := context.WithTimeout(monitorCtx, 3*time.Second)
		defer cancel()
		if err := owner.Ping(ctx); err != nil {
			if monitorCtx.Err() == nil {
				close(lost)
			}
			return errPostgresOwnerLost
		}
		return nil
	}
	pool := stdlib.OpenDB(*settings,
		stdlib.OptionAfterConnect(func(context.Context, *pgx.Conn) error { return verifyOwner() }),
		stdlib.OptionResetSession(func(context.Context, *pgx.Conn) error {
			if !ownerAvailable() {
				return driver.ErrBadConn
			}
			return nil
		}),
	)
	pool.SetMaxOpenConns(16)
	pool.SetMaxIdleConns(4)
	pool.SetConnMaxIdleTime(5 * time.Minute)
	closePostgres := func() error {
		stopMonitor()
		err := pool.Close()
		ownerMu.Lock()
		defer ownerMu.Unlock()
		return errors.Join(err, closeOwner())
	}
	if err := pool.PingContext(ctx); err != nil {
		_ = closePostgres()
		if errors.Is(err, errPostgresOwnerLost) {
			return nil, nil, nil, errPostgresOwnerLost
		}
		return nil, nil, nil, errors.New("无法初始化 PostgreSQL 连接池，请检查数据库可用连接数")
	}
	conn, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		_ = closePostgres()
		return nil, nil, nil, errors.New("无法初始化 PostgreSQL 存储")
	}
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-monitorCtx.Done():
				return
			case <-ticker.C:
				if verifyOwner() != nil {
					return
				}
			}
		}
	}()
	return conn, closePostgres, lost, nil
}

// 账号和会话的生成锁仍在进程内；应用和迁移工具不能同时操作同一套数据库表。
func lockPostgresGateway(ctx context.Context, owner *pgx.Conn) error {
	var acquired bool
	if err := owner.QueryRow(ctx, "SELECT pg_try_advisory_lock(hashtext('claude2api-owner'), hashtext(current_schema()))").Scan(&acquired); err != nil {
		return errors.New("无法锁定 PostgreSQL 存储，请检查数据库和 schema")
	}
	if !acquired {
		return errors.New("此 PostgreSQL 存储已被一个网关或迁移进程使用，请先停止该进程")
	}
	return nil
}

func postgresOwnerContext(ctx context.Context, lost <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		select {
		case <-ctx.Done():
		case <-lost:
			cancel(errPostgresOwnerLost)
		}
	}()
	return ctx, func() { cancel(nil) }
}

func migratePostgresSchema(ctx context.Context, conn *gorm.DB) error {
	models := append(databaseModels(), &databaseImport{})
	if err := conn.WithContext(ctx).AutoMigrate(models...); err != nil {
		return fmt.Errorf("初始化 PostgreSQL 表结构失败: %w", err)
	}
	return nil
}

// nowUTC 返回 UTC 时间戳。
func nowUTC() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}
