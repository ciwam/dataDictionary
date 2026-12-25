// Package mysql 实现 MySQL 元数据采集（information_schema，5.7/8.0 兼容）。
package mysql

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"datadict/internal/config"
	"datadict/internal/filter"
	"datadict/internal/model"
	"datadict/internal/source"
	"datadict/internal/tlsutil"
)

type collector struct {
	name string
	cfg  config.DataSource
	defs config.MysqlDefaults
	log  *slog.Logger

	db       *sql.DB
	endpoint string
	// isV57 实例是否 5.7（connect 时探测 VERSION()）：5.7 的索引 COLLATION='D'
	// 仅是 DDL 语法解析标记，索引实际仍按升序存储（§3.1/§3.2.4），降序标注需区分
	isV57 bool
}

func init() {
	source.Register("mysql", func(ctx context.Context, cfg config.DataSource, defs *config.Config) (source.DataSource, error) {
		d := config.MysqlDefaults{}
		if defs != nil {
			d = defs.Mysql
		}
		return newCollector(ctx, cfg, d, nil), nil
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
	// §7.1：insecure_skip_verify=true 跳过证书校验属安全相关配置，须输出
	// warning 日志供用户与审计方知悉（中间人风险已引入）
	if cfg.InsecureSkipVerify {
		log.Warn("insecure_skip_verify=true：TLS 证书校验将被跳过（存在中间人风险）", "source", cfg.Name, "type", "mysql")
	}
	// §7.1：url 路径库名段非空时等价 database 字段（只采该库）。DSN 里的
	// DBName 对 information_schema 查询无约束，不回填 Run 会遍历全部库
	if cfg.Database == "" && cfg.URL != "" {
		if db := databaseFromURL(cfg.URL); db != "" {
			cfg.Database = db
		}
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

// databaseFromURL 提取 mysql://…/db 路径段中的库名（percent-decoding）。
func databaseFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(u.Path, "/")
}

func (c *collector) Name() string { return c.name }
func (c *collector) Type() string { return "mysql" }

// Close 释放连接池（驱动后台连接由进程回收，主动关闭避免泄漏）。
func (c *collector) Close() error {
	if c.db != nil {
		err := c.db.Close()
		c.db = nil
		return err
	}
	return nil
}

// buildDSN 装配连接串。cfg.CACert 非空时注册自定义 TLS 配置（RootCAs），
// 自签 CA 场景可校验服务端身份（§7.1 ca_cert 四源通用），不再被迫 skip-verify。
// CA 读取/解析失败直接返回错误（整源失败），不静默降级 skip-verify——
// 降级后连接照常成功，用户以为启用了 CA 校验，实际服务端身份完全不校验。
func buildDSN(cfg config.DataSource) (string, error) {
	if cfg.URL != "" {
		return toDriverDSN(cfg.Name, cfg.URL, cfg.TLS, cfg.CACert, cfg.InsecureSkipVerify, cfg.User, cfg.Password)
	}
	host := cfg.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := cfg.Port
	if port == 0 {
		port = 3306
	}
	// FormatDSN 自动处理密码/用户名的转义（密码含 @ : / 等特殊字符时不会被破坏）
	dcfg := mysql.NewConfig()
	dcfg.User = cfg.User
	dcfg.Passwd = cfg.Password
	dcfg.Net = "tcp"
	dcfg.Addr = net.JoinHostPort(host, strconv.Itoa(port))
	dcfg.Params = map[string]string{"charset": "utf8mb4", "parseTime": "false"}
	dcfg.Timeout = 5 * time.Second
	dcfg.ReadTimeout = 30 * time.Second
	dcfg.WriteTimeout = 5 * time.Second
	if cfg.TLS != nil && *cfg.TLS {
		tlsName, err := registerCATLS(cfg.Name, cfg.CACert, cfg.InsecureSkipVerify)
		if err != nil {
			// CA 装配失败整源失败（与 mongo/redis/es 口径一致）：
			// 静默降级 skip-verify 会让用户误以为启用了 CA 校验（中间人风险）
			return "", fmt.Errorf("mysql 数据源 %s tls: %w", cfg.Name, err)
		}
		dcfg.TLSConfig = tlsName
	}
	return dcfg.FormatDSN(), nil
}

// registerCATLS 依据 ca_cert（PEM 路径或 PEM 内容）注册驱动自定义 TLS 配置，
// 返回注册名。有 CA 时校验服务端证书；无 CA 时按 insecure_skip_verify 决定
// 是否跳过校验。注册名按数据源唯一化：RegisterTLSConfig 是进程级全局注册表，
// 固定键名会让多 MySQL 数据源（并发采集）后注册者覆盖先注册者，先建连的源
// 在连接池扩容/重连时拿到别的源的 CA，TLS 校验行为不可预期。
func registerCATLS(dsName, caCert string, insecureSkipVerify bool) (string, error) {
	name := tlsConfigName(dsName)
	tlsCfg := &tls.Config{InsecureSkipVerify: insecureSkipVerify}
	if caCert != "" {
		pem, err := tlsutil.CACertBytes(caCert)
		if err != nil {
			return "", fmt.Errorf("read ca_cert: %w", err)
		}
		pool, err := tlsutil.BuildCertPool(pem)
		if err != nil {
			return "", err
		}
		tlsCfg.RootCAs = pool
		tlsCfg.InsecureSkipVerify = false
	}
	if err := mysql.RegisterTLSConfig(name, tlsCfg); err != nil {
		return "", err
	}
	return name, nil
}

// tlsConfigName 数据源名 → 驱动 TLS 注册键。注册键由数据源名逐字符归一化
//（非 [A-Za-z0-9_-] 转 '_'）生成，不同名字可归一化碰撞出同一键（如 "a.b" 与
// "a-b"）；RegisterTLSConfig 是进程级全局注册表，后注册者覆盖先注册者，并发
// 采集下先建连的源在连接池重连时会拿到别的源的 tls.Config。故追加对原始名
// 的 fnv32 短哈希消歧，保证不同数据源名不会碰撞。
func tlsConfigName(dsName string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(dsName))
	var b strings.Builder
	fmt.Fprintf(&b, "datadict-%s-%08x", sanitizeTLSName(dsName), h.Sum32())
	return b.String()
}

// sanitizeTLSName 非 [A-Za-z0-9_-] 字符转 '_'，避免特殊字符影响 DSN 参数解析。
func sanitizeTLSName(dsName string) string {
	var b strings.Builder
	for _, r := range dsName {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// toDriverDSN 把通用 URL 形式转换为 go-sql-driver DSN。
// 用 net/url.Parse 拆解：user/pass 自动 percent-decoding（密码含 @ : / 等
// 特殊字符不会错位），query 参数白名单透传。
// tlsCfg：URL 未自带 tls 参数且配置树显式 tls:true 时兜底启用；
// caCert 非空时注册按数据源唯一的 RootCAs 自定义 TLS（自签 CA 可校验），
// CA 装配失败返回错误（不静默降级 skip-verify）。
// urlUser/urlPass：§7.1 url 与分字段并存时「以 url 为准，分字段仅作缺省补齐」
// ——URL 未携带 userinfo 时回填分字段凭据。
func toDriverDSN(dsName, raw string, tlsCfg *bool, caCert string, insecureSkipVerify bool, urlUser, urlPass string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// 无法解析时原样透传（驱动侧报错，信息更准确）
		return raw, nil
	}
	dcfg := mysql.NewConfig()
	if u.User != nil {
		dcfg.User = u.User.Username()
		dcfg.Passwd, _ = u.User.Password()
	} else if urlUser != "" || urlPass != "" {
		dcfg.User = urlUser
		dcfg.Passwd = urlPass
	}
	host := u.Hostname()
	if host == "" {
		host = "127.0.0.1"
	}
	port := u.Port()
	if port == "" {
		port = "3306"
	}
	dcfg.Net = "tcp"
	dcfg.Addr = net.JoinHostPort(host, port)
	dcfg.DBName = strings.TrimPrefix(u.Path, "/")
	params := map[string]string{"charset": "utf8mb4", "parseTime": "false"}
	for k, vs := range u.Query() {
		switch k {
		case "charset", "parseTime", "loc", "timeout", "readTimeout", "writeTimeout", "tls":
			if len(vs) > 0 {
				params[k] = vs[0]
			}
		}
	}
	dcfg.Params = params
	dcfg.Timeout = 5 * time.Second
	dcfg.ReadTimeout = 30 * time.Second
	dcfg.WriteTimeout = 5 * time.Second
	// URL 未带 tls 参数且配置树显式 tls:true 时兜底启用传输加密
	if tlsCfg != nil && *tlsCfg {
		if _, ok := params["tls"]; !ok {
			// 有 CA 且未显式跳过校验时注册 RootCAs，真正校验服务端身份；
			// CA 装配失败整源失败，不静默降级 skip-verify
			if caCert != "" && !insecureSkipVerify {
				name, err := registerCATLS(dsName, caCert, false)
				if err != nil {
					return "", err
				}
				dcfg.TLSConfig = name
				return dcfg.FormatDSN(), nil
			}
			dcfg.TLSConfig = "skip-verify"
		}
	}
	return dcfg.FormatDSN(), nil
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
	dsn, err := buildDSN(c.cfg)
	if err != nil {
		return nil, fmt.Errorf("build dsn mysql %s: %w", c.name, err)
	}
	// ca_cert 配置了但 TLS 未启用：连接以明文建立且证书不被加载，属安全相关
	// 静默降级，至少让用户知道证书未被使用（§7.1 四源通用口径）
	if c.cfg.CACert != "" && (c.cfg.TLS == nil || !*c.cfg.TLS) {
		c.log.Warn("ca_cert 已配置但 tls 未启用，证书不会被使用且连接未加密（如需加密请显式配置 tls: true）", "source", c.name)
	}
	db, err := sql.Open("mysql", dsn)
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
	// 探测实例版本：5.7 的索引 COLLATION='D' 仅是 DDL 标记、实际仍升序存储，
	// 降序标注需按版本区分（§3.1/§3.2.4）；探测失败按 8.0 处理（仅影响标注措辞）
	if v, err := selectVersion(db); err == nil && strings.HasPrefix(v, "5.7") {
		c.isV57 = true
	}
	c.db = db
	return db, nil
}

// selectVersion 查询 SELECT VERSION()。
func selectVersion(db *sql.DB) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var v string
	if err := db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&v); err != nil {
		return "", err
	}
	return v, nil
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

	// 2. 库过滤：cfg.Database 非空时只采该库（§7.1：url 路径/库名段等价
	// database 字段），再叠加 include/exclude 二次过滤
	var targets []schemaInfo
	for _, s := range schemas {
		if c.cfg.Database != "" && s.Name != c.cfg.Database {
			continue
		}
		if f.MatchDatabase(s.Name) {
			targets = append(targets, s)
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
	for i, target := range targets {
		wg.Add(1)
		go func(i int, name, charset string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				report("database="+name, ctx.Err())
				return
			}
			dbModel, err := c.collectSchema(ctx, db, name, charset, f)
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
		}(i, target.Name, target.Charset)
	}
	wg.Wait()

	// 成功路径返回非 nil 空切片：nil 仅用于 report("") 的整源失败路径，
	// 便于调用方区分「无匹配对象」与「整源失败」（§2.6）
	out := make([]model.Database, 0, len(results))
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

func (c *collector) collectSchema(ctx context.Context, db *sql.DB, name, charset string, f *filter.Filter) (*model.Database, error) {
	ctx2, cancel := context.WithTimeout(ctx, time.Duration(c.defs.QueryTimeout)*time.Second)
	defer cancel()

	dbModel := &model.Database{
		Source:  c.name,
		Type:    "mysql",
		Name:    name,
		Charset: charset,
		Extra:   map[string]string{model.ExtraEndpoint: c.endpoint},
	}

	// 每库 4 条批量 SQL（§3.2.6）
	tables, err := c.listTables(ctx2, db, name)
	if err != nil {
		return nil, wrapPerm(err)
	}
	// 表级过滤（§3.3）：include_tables/exclude_tables 在组装前生效，
	// 被排除的表连同其列/索引/外键一并跳过
	filtered := make([]rawTable, 0, len(tables))
	for _, t := range tables {
		if f.MatchTable(name, t.Name) {
			filtered = append(filtered, t)
		}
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
	dbModel.Tables = assembleTables(ctx2, name, filtered, columns, indexes, fks, c)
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
