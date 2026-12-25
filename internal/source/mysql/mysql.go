// Package mysql 实现 MySQL 元数据采集（information_schema，5.7/8.0 兼容）。
package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"datadict/internal/config"
	"datadict/internal/filter"
	"datadict/internal/model"
	"datadict/internal/source"
)

type collector struct {
	name string
	cfg  config.DataSource
	defs config.MysqlDefaults
	log  *slog.Logger

	db       *sql.DB
	version  string // SELECT VERSION() 结果，用于 8.0 特性门控
	isV8     bool
	genExpr  bool // GENERATION_EXPRESSION 可查（5.7.6+/8.0）
	endpoint string
}

func init() {
	source.Register("mysql", func(ctx context.Context, cfg config.DataSource) (source.DataSource, error) {
		return newCollector(ctx, cfg, config.MysqlDefaults{}, nil), nil
	})
}

// SetDefaults 由 cmd 层在构建前注入全局 mysql.* 默认值。
func SetDefaults(cfg config.DataSource, defs config.MysqlDefaults) config.DataSource {
	if cfg.RowCountMode == "" {
		cfg.RowCountMode = defs.RowCountMode
	}
	if cfg.ExactThreshold <= 0 {
		cfg.ExactThreshold = defs.ExactThreshold
	}
	return cfg
}

func newCollector(ctx context.Context, cfg config.DataSource, defs config.MysqlDefaults, log *slog.Logger) *collector {
	if log == nil {
		log = slog.Default()
	}
	endpoint := cfg.Host
	if cfg.Port != 0 {
		endpoint = fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	}
	if cfg.URL != "" {
		if ep := endpointFromURL(cfg.URL); ep != "" {
			endpoint = ep
		}
	}
	return &collector{
		name:     cfg.Name,
		cfg:      cfg,
		defs:     defs,
		log:      log,
		endpoint: endpoint,
	}
}

func endpointFromURL(raw string) string {
	// mysql://user:pass@host:port/db?...
	s := raw
	for _, prefix := range []string{"mysql://"} {
		if len(s) > len(prefix) && s[:len(prefix)] == prefix {
			s = s[len(prefix):]
			break
		}
	}
	if at := strings.IndexByte(s, '@'); at >= 0 {
		s = s[at+1:]
	}
	if q := strings.IndexAny(s, "?/"); q >= 0 {
		s = s[:q]
	}
	return s
}

func (c *collector) Name() string { return c.name }
func (c *collector) Type() string { return "mysql" }

func buildDSN(cfg config.DataSource) string {
	if cfg.URL != "" {
		return toDriverDSN(cfg.URL)
	}
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/?charset=utf8mb4&parseTime=false&timeout=5s&readTimeout=30s&writeTimeout=5s",
		cfg.User, cfg.Password, cfg.Host, cfg.Port)
	if cfg.TLS != nil && *cfg.TLS {
		dsn += "&tls=skip-verify"
	}
	return dsn
}

// toDriverDSN 把通用 URL 形式转换为 go-sql-driver DSN。
func toDriverDSN(raw string) string {
	s := strings.TrimPrefix(raw, "mysql://")
	user := ""
	if at := strings.IndexByte(s, '@'); at >= 0 {
		user = s[:at]
		s = s[at+1:]
	}
	hostPort := s
	db := ""
	if idx := strings.IndexByte(hostPort, '/'); idx >= 0 {
		hostPort = hostPort[:idx]
		rest := s[idx+1:]
		if q := strings.IndexByte(rest, '?'); q >= 0 {
			db = rest[:q]
		} else {
			db = rest
		}
	}
	if q := strings.IndexByte(hostPort, '?'); q >= 0 {
		hostPort = hostPort[:q]
	}
	return fmt.Sprintf("%s@tcp(%s)/%s?charset=utf8mb4&parseTime=false&timeout=5s&readTimeout=30s&writeTimeout=5s",
		user, hostPort, db)
}

func (c *collector) Ping(ctx context.Context) error {
	db, err := c.connect(ctx)
	if err != nil {
		return err
	}
	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return db.PingContext(ctx2)
}

func (c *collector) connect(ctx context.Context) (*sql.DB, error) {
	if c.db != nil {
		return c.db, nil
	}
	db, err := sql.Open("mysql", buildDSN(c.cfg))
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	workers := c.defs.Workers
	if workers <= 0 {
		workers = 4
	}
	maxOpen := c.defs.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = workers + 2
	}
	maxIdle := c.defs.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = workers
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(10 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)
	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx2); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect mysql %s: %w", config.RedactURL(c.cfg.URL), err)
	}
	// 版本探测：8.0 特性门控（§3.1）
	var version string
	if err := db.QueryRowContext(ctx2, "SELECT VERSION()").Scan(&version); err == nil {
		c.version = version
		c.isV8 = strings.HasPrefix(version, "8.")
		c.genExpr = c.isV8 || isAtLeast(version, 5, 7, 6)
	}
	c.db = db
	return db, nil
}

func isAtLeast(version string, maj, min, patch int) bool {
	var a, b, c int
	if _, err := fmt.Sscanf(version, "%d.%d.%d", &a, &b, &c); err != nil {
		return false
	}
	if a != maj {
		return a > maj
	}
	if b != min {
		return b > min
	}
	return c >= patch
}

func (c *collector) Run(ctx context.Context, f *filter.Filter, report func(scope string, err error)) []model.Database {
	db, err := c.connect(ctx)
	if err != nil {
		report("", err)
		return nil
	}

	// 1. 库清单（§3.2.1）
	schemas, err := c.listSchemas(ctx, db)
	if err != nil {
		report("", fmt.Errorf("list schemas: %w", err))
		return nil
	}

	// 2. 按库过滤
	var targets []string
	for _, s := range schemas {
		if f.MatchDatabase(s.Name) {
			targets = append(targets, s.Name)
		}
	}

	// 3. 库级并发采集（§3.4）
	workers := c.defs.Workers
	if workers <= 0 {
		workers = 4
	}
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		results = make([]*model.Database, len(targets))
		sem     = make(chan struct{}, workers)
	)
	for i, name := range targets {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				report("database="+name, ctx.Err())
				return
			}
			dbModel, err := c.collectSchema(ctx, db, name)
			if err != nil {
				if errors.Is(err, errPermissionDenied) {
					report("database="+name, fmt.Errorf("权限不足，跳过: %w", err))
				} else {
					report("database="+name, err)
				}
				return
			}
			mu.Lock()
			results[i] = dbModel
			mu.Unlock()
			c.log.Debug("schema done", "schema", name)
		}(i, name)
	}
	wg.Wait()

	var out []model.Database
	for _, r := range results {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out
}

var errPermissionDenied = errors.New("permission denied")

type schemaInfo struct {
	Name    string
	Charset string
}

func (c *collector) listSchemas(ctx context.Context, db *sql.DB) ([]schemaInfo, error) {
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx2,
		`SELECT SCHEMA_NAME, DEFAULT_CHARACTER_SET_NAME, DEFAULT_COLLATION_NAME
		 FROM information_schema.SCHEMATA ORDER BY SCHEMA_NAME`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []schemaInfo
	for rows.Next() {
		var s schemaInfo
		if err := rows.Scan(&s.Name, &s.Charset, new(string)); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// errno 权限类错误码（§3.3）：1044 ER_DBACCESS_DENIED_ERROR、
// 1142 ER_TABLEACCESS_DENIED_ERROR、1143 ER_COLUMNACCESS_DENIED_ERROR。
const (
	errnoPermissionDenied1 = 1044
	errnoPermissionDenied2 = 1142
	errnoPermissionDenied3 = 1143
)

func (c *collector) collectSchema(ctx context.Context, db *sql.DB, name string) (*model.Database, error) {
	ctx2, cancel := context.WithTimeout(ctx, time.Duration(c.defs.QueryTimeout)*time.Second)
	defer cancel()

	dbModel := &model.Database{
		Source:  c.name,
		Type:    "mysql",
		Name:    name,
		Charset: "",
		Extra:   map[string]string{model.ExtraEndpoint: c.endpoint},
	}

	// 每库 4 条批量 SQL（§3.2.6）
	tables, err := c.listTables(ctx2, db, name)
	if err != nil {
		return nil, wrapPerm(err)
	}
	columns, err := c.listColumns(ctx2, db, name)
	if err != nil {
		return nil, wrapPerm(err)
	}
	indexes, err := c.listIndexes(ctx2, db, name)
	if err != nil {
		return nil, wrapPerm(err)
	}
	fks, err := c.listForeignKeys(ctx2, db, name)
	if err != nil {
		return nil, wrapPerm(err)
	}

	// 组装树形结构
	dbModel.Tables = assembleTables(name, tables, columns, indexes, fks, c)
	return dbModel, nil
}

func wrapPerm(err error) error {
	var me *mysql.MySQLError
	if errors.As(err, &me) && (me.Number == errnoPermissionDenied1 ||
		me.Number == errnoPermissionDenied2 || me.Number == errnoPermissionDenied3) {
		return fmt.Errorf("%w: %v", errPermissionDenied, err)
	}
	return err
}
