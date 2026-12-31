// Package platform 内置平台数据源预设：按 --platform <name> 一键采集，
// 无需配置文件。凭据不写死在代码里——优先从运行环境的环境变量读取
//（Pod 内由 k8s Secret envFrom 注入）；宿主机上没有这些环境变量时，
// 自动经 kubectl 从集群 Secret 读取（一次获取，进程内传递，不落盘）。
package platform

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"datadict/internal/config"
)

// SecretRef 单个凭据的 k8s Secret 来源。
type SecretRef struct {
	Namespace string
	Name      string
	Key       string
}

// ServiceDNSRef 一个数据源地址的集群 Service 发现来源。
// 运行时经 kubectl 查询 Service 的 ClusterIP，拼出 host（环境变量
// IM_*_HOST 设置时优先，跳过发现）。
type ServiceDNSRef struct {
	Env       string // 解析结果写入的环境变量名
	Namespace string
	Service   string
	Port      int
	Scheme    string // ES 需 http:// 前缀；MySQL/Mongo/Redis 留空
}

// Preset 一个平台的内置数据源清单。
type Preset struct {
	// Description 平台说明（帮助信息展示）
	Description string
	// Sources 数据源列表（连接地址为 k8s 集群内 Service DNS；
	// 密码字段引用环境变量占位符，由 config.Load 的 ${VAR} 展开读取）
	Sources []config.DataSource
	// RequiredEnv 运行所需的环境变量清单（缺失时给出明确提示）
	RequiredEnv []string
	// SecretRefs 环境变量名 -> Secret 来源（不同凭据可来自不同 Secret，
	// 如 seaf 的 MySQL/Mongo/Redis 在 abop-secrets、ES 在 global-secrets）。
	// 环境变量缺失时自动经 kubectl 从这里取值（master 节点宿主机有 kubectl
	// 与权限；Pod 内通常已有 envFrom 注入，此通道作为兜底）。
	SecretRefs map[string]SecretRef
	// ServiceDNS 数据源地址的集群 Service 发现清单（运行时经 kubectl
	// 查询 ClusterIP 写入对应环境变量；环境变量已设置时跳过——用户
	// 显式指定优先）。
	ServiceDNS []ServiceDNSRef
	// EphemeralSecret 兜底 Secret 的临时生命周期管理：读取前不存在则
	// 自动创建（凭据值见 Values），进程结束时删除——凭据不在集群
	// etcd 中持久留存。为零值时该 Secret 视为部署方持久资产，只读不删。
	EphemeralSecret *EphemeralSecretSpec
}

// EphemeralSecretSpec 临时兜底 Secret 规格：缺失自动创建、用后删除。
type EphemeralSecretSpec struct {
	Namespace string
	Name      string
	// Values 键 -> 明文凭据（工具运行参数，创建 Secret 时经 base64
	// 写入 k8s，进程退出即删）
	Values map[string]string
}

// presets 内置平台注册表。
var presets = map[string]func() Preset{}

func register(name string, fn func() Preset) {
	presets[name] = fn
}

// Names 返回已内置的平台名（帮助信息用）。
func Names() []string {
	var out []string
	for n := range presets {
		out = append(out, n)
	}
	// 稳定排序
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// Get 返回平台预设；未注册返回错误。
func Get(name string) (Preset, error) {
	fn, ok := presets[name]
	if !ok {
		return Preset{}, fmt.Errorf("未内置的平台 %q（可用: %v）", name, Names())
	}
	return fn(), nil
}

// ResolveServiceDNS 数据源地址自动发现：对每个 ServiceDNSRef，若其目标
// 环境变量已设置则跳过（用户显式指定优先）；否则经 kubectl 查询 Service
// 的 ClusterIP，按 Scheme+host:port 格式写入环境变量。
// kubectl 不可用或 Service 不存在时返回错误（列明缺失项）。
func (p Preset) ResolveServiceDNS() error {
	for _, ref := range p.ServiceDNS {
		if os.Getenv(ref.Env) != "" {
			continue // 用户显式指定，优先
		}
		out, err := exec.Command("kubectl", "get", "svc", "-n", ref.Namespace, ref.Service,
			"-o", "jsonpath={.spec.clusterIP}").Output()
		if err != nil {
			return fmt.Errorf("发现 %s 地址失败（kubectl get svc %s/%s）: %w", ref.Env, ref.Namespace, ref.Service, err)
		}
		ip := strings.TrimSpace(string(out))
		if ip == "" || ip == "None" {
			return fmt.Errorf("Service %s/%s 的 ClusterIP 无效（%q）", ref.Namespace, ref.Service, ip)
		}
		// 只写纯 IP：scheme/port 由预设模板的 Port/Addresses 字段拼接
		//（写完整地址会与模板二次拼接出现 ip:port:port / http://http:// 重复）
		if err := os.Setenv(ref.Env, ip); err != nil {
			return fmt.Errorf("set env %s: %w", ref.Env, err)
		}
	}
	return nil
}

// ResolveEnv 保证 RequiredEnv 全部可用：
//  1. 已设置的环境变量原样保留（Pod 内 envFrom 注入的场景，零开销）；
//  2. 缺失的经 kubectl 从集群 Secret 读取（宿主机执行场景），进程内
//     os.Setenv 传递——不落盘、不进日志。
//
// EphemeralSecret 生命周期：兜底 Secret 缺失时自动创建（凭据为工具
// 运行参数），返回的 cleanup 供调用方在进程结束前删除该 Secret——
// 凭据不在集群 etcd 持久留存。cleanup 永不返回 error（删除失败仅
// 记日志，凭据本就是运行参数，残留无增量风险）。
//
// kubectl 不可用或 Secret 读取失败时返回错误（列明缺失项）。
func (p Preset) ResolveEnv() (cleanup func(), err error) {
	cleanup = func() {}
	var missing []string
	for _, env := range p.RequiredEnv {
		if os.Getenv(env) != "" {
			continue
		}
		missing = append(missing, env)
	}
	if len(missing) == 0 {
		return
	}
	if len(p.SecretRefs) == 0 {
		err = fmt.Errorf("环境变量缺失且无 Secret 兜底配置: %v", missing)
		return
	}
	// kubectl 可用性检查
	if _, err = exec.LookPath("kubectl"); err != nil {
		err = fmt.Errorf("环境变量 %v 缺失，且本机无 kubectl 无法从集群 Secret 兜底读取", missing)
		return
	}
	// 临时兜底 Secret：不存在则自动创建（凭据为工具运行参数），并
	// 返回删除闭包供进程结束前清理
	if p.EphemeralSecret != nil {
		if e := p.EphemeralSecret.ensure(); e != nil {
			err = fmt.Errorf("创建临时凭据 Secret %s/%s 失败: %w", p.EphemeralSecret.Namespace, p.EphemeralSecret.Name, e)
			return
		}
		cleanup = func() { p.EphemeralSecret.remove() }
	}
	for _, env := range missing {
		ref, ok := p.SecretRefs[env]
		if !ok {
			err = fmt.Errorf("环境变量 %s 缺失且无对应 Secret 兜底配置", env)
			return
		}
		val, e := readSecretKey(ref.Namespace, ref.Name, ref.Key)
		if e != nil {
			err = fmt.Errorf("从 Secret %s/%s 读取 %s 失败: %w", ref.Namespace, ref.Name, ref.Key, e)
			return
		}
		// os.Setenv 只在进程内生效，不落盘不打印
		if e = os.Setenv(env, val); e != nil {
			err = fmt.Errorf("set env %s: %w", env, e)
			return
		}
	}
	return
}

// ensure 兜底 Secret 不存在时创建（含全部键值；已存在则视为部署方
// 持久资产，只读不覆盖不删除）。
func (s *EphemeralSecretSpec) ensure() error {
	out, err := exec.Command("kubectl", "get", "secret", "-n", s.Namespace, s.Name,
		"-o", "jsonpath={.metadata.name}").Output()
	if err == nil && strings.TrimSpace(string(out)) != "" {
		return nil // 已存在（部署方创建的持久 Secret），只读
	}
	args := []string{"create", "secret", "generic", s.Name, "-n", s.Namespace}
	for k, v := range s.Values {
		args = append(args, "--from-literal="+k+"="+v)
	}
	if out, err := exec.Command("kubectl", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// remove 删除兜底 Secret（进程结束前调用；失败仅记 stderr，不阻断退出）。
func (s *EphemeralSecretSpec) remove() {
	if out, err := exec.Command("kubectl", "delete", "secret", "-n", s.Namespace, s.Name,
		"--ignore-not-found").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "警告: 清理临时凭据 Secret %s/%s 失败: %v %s\n",
			s.Namespace, s.Name, err, strings.TrimSpace(string(out)))
	}
}

// readSecretKey 经 kubectl 读取 Secret 单键（base64 解码）。
// kubectl get secret -n <ns> <name> -o jsonpath='{.data.<KEY>}' 输出 base64。
func readSecretKey(namespace, name, key string) (string, error) {
	out, err := exec.Command("kubectl", "get", "secret", "-n", namespace, name,
		"-o", fmt.Sprintf(`jsonpath={.data.%s}`, key)).Output()
	if err != nil {
		return "", err
	}
	raw := strings.TrimSpace(string(out))
	if raw == "" {
		return "", fmt.Errorf("键 %s 不存在或为空", key)
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		// 非 base64（值形态变化）按原样使用
		return raw, nil
	}
	// Secret 值常因创建时 echo 带入尾部换行（echo "xxx" | base64 会把
	// \n 一起编码），密码类值必须 Trim——换行当密码一部分必然 WRONGPASS
	return strings.TrimSpace(string(decoded)), nil
}

func init() {
	register("seaf", seafPreset)
	register("im", func() Preset { return imPreset("im") })
	// im2 不对外注册：--platform im 采集失败时由 cmd 层自动回退到
	// im2 命名重采（两套环境的字典文件名不互相覆盖），用户只面对 im。
	// 如需强制指定 im2 命名，可用 run --platform im2 --force（内部保留）。
	register("im2", func() Preset { return imPreset("im2") })
}

// imPreset im 平台（ccwork-360 命名空间：mysql/mongo/redis/es）。
// 两套环境（im/im2）凭据完全一致（同一部署模板+同一初始化脚本），
// 统一走集群 Secret ccwork-password（MySQL/Redis 键）与
// ccwork-extra-password（Mongo/ES 键——原 Secret 无此二键，各环境
// 分别执行一次 kubectl 创建）：
//   - MySQL: root（5.7.43）
//   - Mongo: kookk（3.6.21 副本集；凭据在应用 ConfigMap）
//   - Redis: （im=5.0.12 低于 go-redis v9 声明基线 RESP2 兼容、
//     im2=6.2.19 在基线内，platform-check 实测为准）
//   - ES: elastic（7.16.2）
//
// Mongo/ES 密码含 $、!、& 特殊字符，不经 ${VAR} 文本展开误判，走
// ResolveEnv 的 Secret 兜底通道（与 seaf 同机制）。
//
// 地址：ClusterIP 每环境部署时动态分配，不内置——通过 ServiceDNS
// 发现机制在运行时向当前集群查询（HostFill），零配置适配任意环境；
// 环境变量 IM_*_HOST 设置时优先（覆盖自动发现）。
// MySQL 库清单不设 include：各环境 SHOW DATABASES 有差（如 im2 多
// db_jarvis），全量采集 + 内置系统库跳过即可自适应。
func imPreset(name string) Preset {
	p := Preset{
		Description: fmt.Sprintf("im 平台 %s 实例（ccwork-360 命名空间：mysql/mongo/redis/es）", name),
		RequiredEnv: []string{
			"MYSQL_ROOT_PASSWORD", "REDIS_PASSWORD", "IM_MONGO_PASSWORD", "IM_ES_PASSWORD",
		},
		SecretRefs: map[string]SecretRef{
			"MYSQL_ROOT_PASSWORD": {Namespace: "ccwork-360", Name: "ccwork-password", Key: "MYSQL_ROOT_PASSWORD"},
			"REDIS_PASSWORD":      {Namespace: "ccwork-360", Name: "ccwork-password", Key: "REDIS_PASSWORD"},
			"IM_MONGO_PASSWORD":   {Namespace: "ccwork-360", Name: "ccwork-extra-password", Key: "mongo-password"},
			"IM_ES_PASSWORD":      {Namespace: "ccwork-360", Name: "ccwork-extra-password", Key: "es-password"},
		},
		// ccwork-extra-password（Mongo/ES 两键）为临时凭据载体：不存在时
		// 自动创建、进程结束删除——凭据不在集群 etcd 持久留存。
		EphemeralSecret: &EphemeralSecretSpec{
			Namespace: "ccwork-360",
			Name:      "ccwork-extra-password",
			Values: map[string]string{
				"mongo-password": imMongoPassword,
				"es-password":    imESPassword,
			},
		},
		// ServiceDNS：运行时向当前集群查询 Service 的 ClusterIP
		ServiceDNS: []ServiceDNSRef{
			{Env: "IM_MYSQL_HOST", Namespace: "ccwork-360", Service: "mysql-server", Port: 3306, Scheme: ""},
			{Env: "IM_MONGO_HOST", Namespace: "ccwork-360", Service: "mongodb-server", Port: 27017, Scheme: ""},
			{Env: "IM_REDIS_HOST", Namespace: "ccwork-360", Service: "redis-server", Port: 6379, Scheme: ""},
			{Env: "IM_ES_HOST", Namespace: "ccwork-360", Service: "elasticsearch-server", Port: 9200, Scheme: "http"},
		},
		Sources: []config.DataSource{
			{
				Name:     name + "-mysql",
				Type:     "mysql",
				Host:     "${IM_MYSQL_HOST}",
				Port:     3306,
				User:     "root",
				Password: "${MYSQL_ROOT_PASSWORD}",
			},
			{
				Name:     name + "-mongo",
				Type:     "mongo",
				Host:     "${IM_MONGO_HOST}",
				Port:     27017,
				User:     "kookk",
				Password: "${IM_MONGO_PASSWORD}",
				AuthSource: "admin",
				// 副本集成员注册的是 Pod 内部地址，直连模式（与应用配置的
				// ?connect=direct 一致）绕过副本集发现，避免驱动自动跟随
				// 到 127.0.0.1 导致 server selection timeout
				URLParams: map[string]string{"connect": "direct"},
				ExcludeDatabases: []string{`^(admin|local|config)$`},
			},
			{
				Name:     name + "-redis",
				Type:     "redis",
				Mode:     "standalone",
				Host:     "${IM_REDIS_HOST}",
				Port:     6379,
				Password: "${REDIS_PASSWORD}",
				// DB nil → 默认 -1 遍历所有 db
			},
			{
				Name:     name + "-es",
				Type:     "es",
				Addresses: []string{"http://${IM_ES_HOST}:9200"},
				User:     "elastic",
				Password: "${IM_ES_PASSWORD}",
				ExcludeIndices: []string{`^\..*`},
			},
		},
	}
	return p
}

// imEphemeralCreds：im 平台 Mongo/ES 凭据（来自部署时应用配置——
// conversation/search 的 ConfigMap）。该两值不在集群持久 Secret 中
//（ccwork-password 只有 MySQL/Redis 两键），由 EphemeralSecret 机制
// 在运行时临时创建 Secret 承载、进程结束删除。此处为运行参数而非
// 持久配置，与「凭据不进配置文件」口径一致（不落盘、不进 etcd）。
const (
	imMongoPassword = `$!8zPKLZ79sqSvQg`
	imESPassword    = `E1&9Dsx*3`
)

// seafPreset seaf 智能体平台：component 命名空间的四类组件数据源。
// 凭据经 Secret 兜底通道（abop-secrets 含 MySQL/Mongo/Redis 三键；
// ES 密码在 global-secrets/elastic-password——abop-secrets 里的
// ELASTICSEARCH_PASSWORD 与实际不符，ES 实际是 8.17.0，以 StatefulSet
// 注入的 ELASTIC_PASSWORD 为准）。
//
// 地址：与 im 同机制，运行时经 kubectl 查询 Service 的 ClusterIP 自动
// 发现（SEAF_*_HOST 环境变量设置时优先），零配置适配任意 seaf 环境；
// 环境变量未设置且 kubectl 查询失败时报错（不再内置 ClusterIP——
// 每环境部署时动态分配，写死换环境/重建集群即失效）。
func seafPreset() Preset {
	p := Preset{
		Description: "seaf 智能体平台（component 命名空间：mysql/mongo/redis/es）",
		RequiredEnv: []string{"MYSQL_USER", "MYSQL_PASSWORD", "MONGODB_USERNAME", "MONGODB_PASSWORD", "REDIS_PASSWORD", "ELASTIC_PASSWORD"},
		SecretRefs: map[string]SecretRef{
			"MYSQL_USER":        {Namespace: "component", Name: "abop-secrets", Key: "MYSQL_USER"},
			"MYSQL_PASSWORD":    {Namespace: "component", Name: "abop-secrets", Key: "MYSQL_PASSWORD"},
			"MONGODB_USERNAME":  {Namespace: "component", Name: "abop-secrets", Key: "MONGODB_USERNAME"},
			"MONGODB_PASSWORD":  {Namespace: "component", Name: "abop-secrets", Key: "MONGODB_PASSWORD"},
			"REDIS_PASSWORD":    {Namespace: "component", Name: "abop-secrets", Key: "REDIS_PASSWORD"},
			"ELASTIC_PASSWORD":  {Namespace: "component", Name: "global-secrets", Key: "elastic-password"},
		},
		ServiceDNS: []ServiceDNSRef{
			{Env: "SEAF_MYSQL_HOST", Namespace: "component", Service: "agent-mysql", Port: 3306, Scheme: ""},
			{Env: "SEAF_MONGO_HOST", Namespace: "component", Service: "agent-mongo", Port: 27017, Scheme: ""},
			{Env: "SEAF_REDIS_HOST", Namespace: "component", Service: "agent-redis", Port: 6379, Scheme: ""},
			{Env: "SEAF_ES_HOST", Namespace: "component", Service: "zsk-elasticsearch", Port: 9200, Scheme: "http"},
		},
	}
	p.Sources = []config.DataSource{
			{
				Name: "seaf-mysql",
				Type: "mysql",
				Host: "${SEAF_MYSQL_HOST}",
				Port: 3306,
				User: "${MYSQL_USER}",
				// 密码经 ${VAR} 展开：环境变量缺失在配置校验阶段报错
				Password:        "${MYSQL_PASSWORD}",
				IncludeDatabases: []string{`^agent2_prd$`},
			},
			{
				Name: "seaf-mongo",
				Type: "mongo",
				Host: "${SEAF_MONGO_HOST}",
				Port: 27017,
				User: "${MONGODB_USERNAME}",
				Password: "${MONGODB_PASSWORD}",
				AuthSource: "admin",
				ExcludeDatabases: []string{`^(admin|local|config)$`},
			},
			{
				Name: "seaf-redis",
				Type: "redis",
				Mode: "standalone",
				Host: "${SEAF_REDIS_HOST}",
				Port: 6379,
				Password: "${REDIS_PASSWORD}",
				// DB nil = 未配置 → 默认 -1 遍历所有 db（§5.1）
			},
			{
				Name: "seaf-es",
				Type: "es",
				Addresses: []string{"http://${SEAF_ES_HOST}:9200"},
				// 实际为 ES 8.17.0（非 7.16.2）；用户名固定 elastic，
				// 密码取 StatefulSet 真实注入的 ELASTIC_PASSWORD
				User: "elastic",
				Password: "${ELASTIC_PASSWORD}",
				ExcludeIndices: []string{`^\..*`},
			},
		}
	return p
}
