// Package source 定义 DataSource 接口与注册表。
package source

import (
	"context"
	"fmt"

	"datadict/internal/config"
	"datadict/internal/filter"
	"datadict/internal/model"
)

// DataSource 是一种数据库的采集器。一次 Run 遍历该实例下的所有库/表，
// 返回归一化后的 Database 列表。
type DataSource interface {
	Name() string
	Type() string
	Ping(ctx context.Context) error
	// Run 执行采集。filter 由 runner 注入（已编译），采集器对库、表两级
	// 分别调用 MatchDatabase / MatchTable（ES 例外：索引级用专属正则）。
	// 局部错误通过 report 回调上抛（scope 形如 "database=orders" 或
	// "database=orders/table=log_history"，空 scope=整源失败）。
	Run(ctx context.Context, f *filter.Filter, report func(scope string, err error)) []model.Database
}

// Factory 根据数据源配置构建 DataSource。
type Factory func(ctx context.Context, cfg config.DataSource) (DataSource, error)

var registry = map[string]Factory{}

// Register 注册数据源工厂；重复注册 panic（程序错误）。
func Register(dbType string, f Factory) {
	if _, dup := registry[dbType]; dup {
		panic("source: duplicate type " + dbType)
	}
	registry[dbType] = f
}

// New 按配置类型构建 DataSource。
func New(ctx context.Context, cfg config.DataSource) (DataSource, error) {
	f, ok := registry[cfg.Type]
	if !ok {
		return nil, fmt.Errorf("unknown source type %q (supported: mysql, mongo, redis, es)", cfg.Type)
	}
	return f(ctx, cfg)
}
