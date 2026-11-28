package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/router"
	"claude2api/internal/service"
)

func main() {
	if len(os.Args) > 1 {
		if os.Args[1] != "migrate-sqlite" {
			slog.Error("[启动] 未知命令，可用命令：migrate-sqlite")
			os.Exit(2)
		}
		if err := migrateSQLite(os.Args[2:]); err != nil {
			slog.Error("[迁移] 未完成", "err", err)
			os.Exit(1)
		}
		return
	}
	config.Load()
	if err := repository.InitDB(); err != nil {
		slog.Error("[启动] 数据库初始化失败", "err", err)
		os.Exit(1)
	}
	defer repository.CloseDB()
	if lost := repository.DatabaseOwnerLost(); lost != nil {
		go func() {
			<-lost
			slog.Error("[数据库] PostgreSQL 独占连接已中断，停止网关以保护会话，请由服务管理器重启")
			os.Exit(1)
		}()
	}
	slog.Info("[启动] 数据库已就绪", "driver", repository.DatabaseDriver())
	service.StartSessionMaintenance()
	service.StartAccountStatusMonitor()
	router.RunServer()
}

func migrateSQLite(args []string) error {
	flags := flag.NewFlagSet("migrate-sqlite", flag.ContinueOnError)
	source := flags.String("source", "data/app.db", "旧 SQLite 数据文件")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *source == "" {
		return fmt.Errorf("请使用 migrate-sqlite --source 指定旧数据文件")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	tables, err := repository.ImportSQLite(ctx, *source)
	if err != nil {
		return err
	}
	for _, table := range tables {
		slog.Info("[迁移] 已核对数据", "table", table.Name, "rows", table.Rows)
	}
	slog.Info("[迁移] SQLite 已导入 PostgreSQL，原 SQLite 和本地附件未删除")
	return nil
}
