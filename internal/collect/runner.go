// Package collect 采集编排：数据源级并发、错误聚合、进度输出。
package collect

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"datadict/internal/config"
	"datadict/internal/filter"
	"datadict/internal/model"
	"datadict/internal/source"
)

// SourceError 记录一次局部失败。
type SourceError struct {
	Source string // 数据源名
	Scope  string // "database=orders" / "database=x/table=y"；空=整源失败
	Err    error
}

// ErrList 线程安全的错误聚合。
type ErrList struct {
	mu   sync.Mutex
	errs []SourceError
}

func (l *ErrList) Add(e SourceError) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, e)
}

func (l *ErrList) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.errs)
}

// Errors 返回快照。
func (l *ErrList) Errors() []SourceError {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]SourceError, len(l.errs))
	copy(out, l.errs)
	return out
}

// BySource 按数据源名分组（快照序）。
func (l *ErrList) BySource() map[string][]SourceError {
	m := map[string][]SourceError{}
	for _, e := range l.Errors() {
		m[e.Source] = append(m[e.Source], e)
	}
	return m
}

// Result 单数据源采集结果。
type SourceResult struct {
	Config    config.DataSource
	Databases []model.Database
	Failed    bool // 整源失败（Ping 或 Run 空返回且报错）
}

// Result 全部采集结果。
type Result struct {
	Catalog model.Catalog
	ErrList *ErrList
	Sources []SourceResult
}

// Runner 数据源级并发编排。
type Runner struct {
	Cfg    *config.Config
	Logger *slog.Logger
}

// Run 执行全部数据源采集：一级并发（errgroup+SetLimit）、Ping、Run、错误聚合、排序。
// f 为 nil（无全局过滤），每个数据源的 include/exclude 配置在 runOne 内单独编译。
func (r *Runner) Run(ctx context.Context, f *filter.Filter) (*Result, error) {
	start := time.Now()
	el := &ErrList{}
	sources := r.selectSources()
	if len(sources) == 0 {
		return nil, fmt.Errorf("collect: 没有匹配的数据源")
	}

	results := make([]*SourceResult, len(sources))
	sem := make(chan struct{}, r.Cfg.Concurrency)
	var wg sync.WaitGroup
	for i, sc := range sources {
		wg.Add(1)
		go func(i int, sc config.DataSource) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				el.Add(SourceError{Source: sc.Name, Err: ctx.Err()})
				return
			}
			results[i] = r.runOne(ctx, sc, el)
		}(i, sc)
	}
	wg.Wait()

	out := &Result{ErrList: el, Catalog: model.Catalog{GeneratedAt: time.Now()}}
	for i, res := range results {
		if res == nil {
			res = &SourceResult{Config: sources[i], Failed: true}
		}
		out.Sources = append(out.Sources, *res)
		out.Catalog.Databases = append(out.Catalog.Databases, res.Databases...)
	}
	// 按配置顺序对 Databases 排序（Source 与配置 sources 顺序一致时保持稳定）
	stableSortDatabases(out.Catalog.Databases, sources)
	r.Logger.Info("collect done", "sources", len(sources), "databases", len(out.Catalog.Databases),
		"errors", el.Len(), "elapsed", time.Since(start).Round(time.Millisecond))
	return out, nil
}

func (r *Runner) selectSources() []config.DataSource {
	var out []config.DataSource
	for _, s := range r.Cfg.Sources {
		out = append(out, s)
	}
	return out
}

func (r *Runner) runOne(ctx context.Context, sc config.DataSource, el *ErrList) *SourceResult {
	start := time.Now()
	res := &SourceResult{Config: sc}
	logger := r.Logger.With("source", sc.Name, "type", sc.Type)
	// 记录进入时刻的 ctx 状态：仅在本次运行期间才被取消的情况才算源级错误
	//（别的源拖满 --timeout 不应让已成功完成的源背上整源级错误）
	startCtxErr := ctx.Err()

	// report 包装：scope 为空 = 整源失败（§2.6），由这里统一置位 Failed
	report := func(scope string, err error) {
		el.Add(SourceError{Source: sc.Name, Scope: scope, Err: err})
		if scope == "" {
			res.Failed = true
			logger.Error("source failed", "err", err)
		} else {
			logger.Warn("partial failure", "scope", scope, "err", err)
		}
	}

	// 按该数据源自身的 include/exclude 配置编译 Filter（合法配置静默失效
	// 曾导致全量采集；非法正则在此报错并按整源失败处理）
	f, err := filter.Compile(sc.IncludeDatabases, sc.ExcludeDatabases, sc.IncludeTables, sc.ExcludeTables)
	if err != nil {
		report("", fmt.Errorf("filter compile: %w", err))
		return res
	}

	ds, err := source.New(ctx, sc, r.Cfg)
	if err != nil {
		report("", err)
		return res
	}
	defer func() {
		if err := ds.Close(); err != nil {
			logger.Warn("source close failed", "err", err)
		}
	}()
	// §2.6：连接建立类瞬断（连接重置、dial timeout 等）统一重试，共 3 次
	// 尝试、2 次退避——全部经 WithRetry 执行（先裸 Ping 一次再进重试会凑成
	// 4 次尝试、3 次退避，超出方案约定；超时/权限/认证类错误不重试，
	// WithRetry 内判定）
	if err := WithRetry(ctx, DefaultRetryPolicy(), func() error {
		return ds.Ping(ctx)
	}); err != nil {
		report("", fmt.Errorf("ping: %w", err))
		return res
	}
	// Run 返回 nil 且存在空 scope 的 report 记录 = 整源失败（Run 内部已
	// 通过 report("") 置位 Failed）；返回空切片则表示「连接成功但过滤后
	// 无匹配对象」，属合法结果，不得误标（§2.6）
	res.Databases = ds.Run(ctx, f, report)
	if startCtxErr == nil && res.Databases == nil && !res.Failed && ctx.Err() != nil {
		// Run 因总超时/取消中断且未自行上报：补一条整源级错误，保证
		// allFailed 退出码判定（§2.6）不漏判
		res.Failed = true
		report("", ctx.Err())
	}
	logger.Info("source done", "databases", len(res.Databases), "elapsed", time.Since(start).Round(time.Millisecond))
	return res
}

// stableSortDatabases 按 sources 配置顺序稳定排序。
func stableSortDatabases(dbs []model.Database, sources []config.DataSource) {
	order := map[string]int{}
	for i, s := range sources {
		order[s.Name] = i
	}
	// insertion sort 足够（库数量通常 < 1e3）
	for i := 1; i < len(dbs); i++ {
		for j := i; j > 0 && rank(dbs[j], order) < rank(dbs[j-1], order); j-- {
			dbs[j], dbs[j-1] = dbs[j-1], dbs[j]
		}
	}
}

func rank(db model.Database, order map[string]int) int {
	if i, ok := order[db.Source]; ok {
		return i
	}
	return len(order)
}
