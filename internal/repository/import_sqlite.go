package repository

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

const sqliteImportName = "sqlite-v1"

var errSQLiteAlreadyImported = errors.New("目标已经完成 SQLite 导入，不允许再次覆盖")

type databaseImport struct {
	Name      string `gorm:"primaryKey"`
	CreatedAt time.Time
}

type ImportedTable struct {
	Name string
	Rows int64
}

func requireLegacyImport(ctx context.Context, conn *gorm.DB, path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("无法检查旧 SQLite 数据文件")
	}
	conn = conn.WithContext(ctx)
	if !conn.Migrator().HasTable(&databaseImport{}) {
		return legacyImportRequired()
	}
	var marker databaseImport
	err = conn.First(&marker, "name = ?", sqliteImportName).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return legacyImportRequired()
	}
	return err
}

func legacyImportRequired() error {
	return errors.New("发现旧 SQLite 数据，请先停止旧网关并运行 migrate-sqlite 导入 PostgreSQL，避免启动到空库")
}

// ImportSQLite 在一次事务内导入旧库，只读来源，不合并或覆盖目标数据。
func ImportSQLite(ctx context.Context, path string) ([]ImportedTable, error) {
	target, closeTarget, lost, err := openPostgres(ctx)
	if err != nil {
		return nil, err
	}
	defer closeTarget()
	ctx, cancel := postgresOwnerContext(ctx, lost)
	defer cancel()
	if err = checkEmptyImportTarget(target.WithContext(ctx)); err != nil {
		return nil, err
	}
	tables, err := importSQLite(ctx, target, path)
	if errors.Is(context.Cause(ctx), errPostgresOwnerLost) && err != nil {
		return nil, errPostgresOwnerLost
	}
	return tables, err
}

func checkEmptyImportTarget(target *gorm.DB) error {
	if target.Migrator().HasTable(&databaseImport{}) {
		var count int64
		if err := target.Model(&databaseImport{}).Where("name = ?", sqliteImportName).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return errSQLiteAlreadyImported
		}
	}
	for _, model := range databaseModels() {
		if !target.Migrator().HasTable(model) {
			continue
		}
		var id int64
		found := target.Model(model).Select("id").Limit(1).Scan(&id)
		if found.Error != nil {
			return found.Error
		}
		if found.RowsAffected != 0 {
			return errors.New("PostgreSQL 目标库已有业务数据，请使用空目标库进行迁移")
		}
	}
	return nil
}

func importSQLite(ctx context.Context, target *gorm.DB, path string) ([]ImportedTable, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, errors.New("旧 SQLite 数据路径需要检查")
	}
	if info, err := os.Stat(absolute); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("找不到可读取的旧 SQLite 数据文件")
	}
	filePath := filepath.ToSlash(absolute)
	if !strings.HasPrefix(filePath, "/") {
		filePath = "/" + filePath
	}
	dsn := (&url.URL{Scheme: "file", Path: filePath, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}).String()
	source, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil, errors.New("无法只读打开旧 SQLite 数据，请检查文件和备份")
	}
	sourcePool, err := source.DB()
	if err != nil {
		return nil, err
	}
	defer sourcePool.Close()
	sourcePool.SetMaxOpenConns(1)
	var imported []ImportedTable
	err = source.WithContext(ctx).Transaction(func(readTx *gorm.DB) error {
		var names []string
		if err := readTx.Raw("SELECT name FROM sqlite_master WHERE type = 'table'").Scan(&names).Error; err != nil {
			return errors.New("无法读取旧 SQLite 表结构，请检查备份")
		}
		existingTables := make(map[string]bool, len(names))
		for _, name := range names {
			existingTables[name] = true
		}
		if !existingTables["accounts"] || !existingTables["api_keys"] {
			return errors.New("旧 SQLite 文件缺少网关的账号或密钥表，请确认是正确的数据库备份")
		}
		if err := migratePostgresSchema(ctx, target); err != nil {
			return err
		}
		return target.WithContext(ctx).Transaction(func(writeTx *gorm.DB) error {
			if err := checkEmptyImportTarget(writeTx); err != nil {
				return err
			}
			for _, model := range databaseModels() {
				summary, err := importSQLiteTable(readTx, writeTx, model, existingTables)
				if err != nil {
					return err
				}
				if summary.Name != "" {
					imported = append(imported, summary)
				}
			}
			return writeTx.Create(&databaseImport{Name: sqliteImportName}).Error
		})
	})
	if err != nil {
		return nil, err
	}
	return imported, nil
}

func importSQLiteTable(source, target *gorm.DB, model any, existingTables map[string]bool) (ImportedTable, error) {
	statement := &gorm.Statement{DB: target}
	if err := statement.Parse(model); err != nil {
		return ImportedTable{}, err
	}
	if !existingTables[statement.Schema.Table] {
		return ImportedTable{}, nil
	}
	result := ImportedTable{Name: statement.Schema.Table}
	var expected, lastID int64
	if err := source.Table(result.Name).Count(&expected).Error; err != nil {
		return result, importTableError(result.Name, "读取来源行数", err)
	}
	const batchSize = 64
	for result.Rows < expected {
		batch, nextID, err := readImportBatch(source, statement.Schema, lastID, batchSize)
		if err != nil || len(batch) == 0 {
			return result, importTableError(result.Name, "读取来源数据", err)
		}
		// 用原始列值插入，保留时间、ID、false 和 NULL，不触发 GORM 填充默认值。
		write := target.Table(result.Name).Create(&batch)
		if write.Error != nil || write.RowsAffected != int64(len(batch)) {
			return result, importTableError(result.Name, "写入目标数据", write.Error)
		}
		lastID, result.Rows = nextID, result.Rows+write.RowsAffected
	}
	var actual int64
	if err := target.Table(result.Name).Count(&actual).Error; err != nil || actual != expected {
		return result, importTableError(result.Name, "核对目标行数", err)
	}
	if existingTables["sqlite_sequence"] {
		var lastAssigned int64
		if err := source.Raw("SELECT COALESCE(MAX(seq), 0) FROM sqlite_sequence WHERE name = ?", result.Name).Scan(&lastAssigned).Error; err != nil {
			return result, importTableError(result.Name, "读取旧库主键上限", err)
		}
		lastID = max(lastID, lastAssigned)
	}
	// 显式写入主键不会推进 PostgreSQL 序列。ALTER SEQUENCE 与数据一起事务提交。
	if lastID > 0 {
		var sequence string
		lookup := target.Raw("SELECT pg_get_serial_sequence(quote_ident(current_schema()) || '.' || quote_ident(?), 'id')", result.Name)
		if err := lookup.Scan(&sequence).Error; err != nil || sequence == "" {
			return result, importTableError(result.Name, "查找主键序列", err)
		}
		if lastID == math.MaxInt64 {
			return result, importTableError(result.Name, "检查主键范围", nil)
		}
		if err := target.Exec(fmt.Sprintf("ALTER SEQUENCE %s RESTART WITH %d", sequence, lastID+1)).Error; err != nil {
			return result, importTableError(result.Name, "更新主键序列", err)
		}
	}
	return result, nil
}

func readImportBatch(source *gorm.DB, table *schema.Schema, after int64, size int) ([]map[string]any, int64, error) {
	rows, err := source.Table(table.Table).Where("id > ?", after).Order("id").Limit(size).Rows()
	if err != nil {
		return nil, after, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, after, err
	}
	values, pointers := make([]any, len(columns)), make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	batch := make([]map[string]any, 0, size)
	for rows.Next() {
		if err := rows.Scan(pointers...); err != nil {
			return nil, after, err
		}
		row := make(map[string]any, len(columns))
		for i, column := range columns {
			field := table.FieldsByDBName[column]
			if field == nil || !field.Creatable || field.IgnoreMigration {
				continue
			}
			value := values[i]
			if data, ok := value.([]byte); ok {
				value = string(data)
			}
			if number, ok := value.(int64); ok && field.DataType == schema.Bool {
				value = number != 0
			}
			row[column] = value
		}
		id, ok := row["id"].(int64)
		if !ok || id <= after {
			return nil, after, errors.New("来源主键不是有效的递增整数")
		}
		after = id
		batch = append(batch, row)
	}
	return batch, after, rows.Err()
}

// 迁移失败日志不携带原始记录、密钥、Cookie 或 PostgreSQL 带值的错误详情。
func importTableError(table, step string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("迁移 %s：%s未完成（SQLSTATE %s）", table, step, pgErr.Code)
	}
	return fmt.Errorf("迁移 %s：%s未完成", table, step)
}
