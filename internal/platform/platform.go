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

// ResolveEnv 保证 RequiredEnv 全部可用：
//  1. 已设置的环境变量原样保留（Pod 内 envFrom 注入的场景，零开销）；
//  2. 缺失的经 kubectl 从集群 Secret 读取（宿主机执行场景），进程内
//     os.Setenv 传递——不落盘、不进日志。
//
// kubectl 不可用或 Secret 读取失败时返回错误（列明缺失项）。
func (p Preset) ResolveEnv() error {
	var missing []string
	for _, env := range p.RequiredEnv {
		if os.Getenv(env) != "" {
			continue
		}
		missing = append(missing, env)
	}
	if len(missing) == 0 {
		return nil
	}
	if len(p.SecretRefs) == 0 {
		return fmt.Errorf("环境变量缺失且无 Secret 兜底配置: %v", missing)
	}
	// kubectl 可用性检查
	if _, err := exec.LookPath("kubectl"); err != nil {
		return fmt.Errorf("环境变量 %v 缺失，且本机无 kubectl 无法从集群 Secret 兜底读取", missing)
	}
	for _, env := range missing {
		ref, ok := p.SecretRefs[env]
		if !ok {
			return fmt.Errorf("环境变量 %s 缺失且无对应 Secret 兜底配置", env)
		}
		val, err := readSecretKey(ref.Namespace, ref.Name, ref.Key)
		if err != nil {
			return fmt.Errorf("从 Secret %s/%s 读取 %s 失败: %w", ref.Namespace, ref.Name, ref.Key, err)
		}
		// os.Setenv 只在进程内生效，不落盘不打印
		if err := os.Setenv(env, val); err != nil {
			return fmt.Errorf("set env %s: %w", env, err)
		}
	}
	return nil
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
	return string(decoded), nil
}

func init() {
	register("seaf", seafPreset)
	register("im", func() Preset { return imPreset("im", imCluster1) })
	register("im2", func() Preset { return imPreset("im2", imCluster2) })
}

// imCluster 定义一套 im 环境的四源 ClusterIP（两套环境同部署模板、凭据
// 完全一致，仅 ClusterIP 与 MySQL 库清单不同）。
type imCluster struct {
	mysql, mongo, redis, es string
}

// imCluster1 ccwork-im-01 节点环境（MySQL 11 业务库，Redis 5.0.12）。
var imCluster1 = imCluster{
	mysql: "10.99.166.232",
	mongo: "10.105.255.62",
	redis: "10.111.244.87",
	es:    "10.105.243.103",
}

// imCluster2 192.168.199.23 节点环境（MySQL 12 业务库，多 db_jarvis；
// Redis 6.2.19 在基线内）。
var imCluster2 = imCluster{
	mysql: "10.104.20.213",
	mongo: "10.106.98.80",
	redis: "10.105.193.137",
	es:    "10.103.168.119",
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
// 地址用 ClusterIP（与 seaf 同理：宿主机可达 ClusterIP、不可解析 Service DNS）。
// MySQL 库清单不设 include：两环境各自 SHOW DATABASES 有差（im2 多
// db_jarvis），全量采集 + 内置系统库跳过即可自适应。
func imPreset(name string, c imCluster) Preset {
	p := Preset{
		Description: fmt.Sprintf("im 平台 %s 实例（ccwork-360 命名空间：mysql/mongo/redis/es）", name),
		RequiredEnv: []string{"MYSQL_ROOT_PASSWORD", "REDIS_PASSWORD", "IM_MONGO_PASSWORD", "IM_ES_PASSWORD"},
		SecretRefs: map[string]SecretRef{
			"MYSQL_ROOT_PASSWORD": {Namespace: "ccwork-360", Name: "ccwork-password", Key: "MYSQL_ROOT_PASSWORD"},
			"REDIS_PASSWORD":      {Namespace: "ccwork-360", Name: "ccwork-password", Key: "REDIS_PASSWORD"},
			"IM_MONGO_PASSWORD":   {Namespace: "ccwork-360", Name: "ccwork-extra-password", Key: "mongo-password"},
			"IM_ES_PASSWORD":      {Namespace: "ccwork-360", Name: "ccwork-extra-password", Key: "es-password"},
		},
		Sources: []config.DataSource{
			{
				Name:     name + "-mysql",
				Type:     "mysql",
				Host:     c.mysql, // mysql-server.ccwork-360.svc
				Port:     3306,
				User:     "root",
				Password: "${MYSQL_ROOT_PASSWORD}",
			},
			{
				Name:     name + "-mongo",
				Type:     "mongo",
				Host:     c.mongo, // mongodb-server.ccwork-360.svc
				Port:     27017,
				User:     "kookk",
				Password: "${IM_MONGO_PASSWORD}",
				AuthSource: "admin",
				ExcludeDatabases: []string{`^(admin|local|config)$`},
			},
			{
				Name:     name + "-redis",
				Type:     "redis",
				Mode:     "standalone",
				Host:     c.redis, // redis-server.ccwork-360.svc
				Port:     6379,
				Password: "${REDIS_PASSWORD}",
				// DB nil → 默认 -1 遍历所有 db
			},
			{
				Name:     name + "-es",
				Type:     "es",
				Addresses: []string{"http://" + c.es + ":9200"}, // elasticsearch-server.ccwork-360.svc
				User:     "elastic",
				Password: "${IM_ES_PASSWORD}",
				ExcludeIndices: []string{`^\..*`},
			},
		},
	}
	return p
}

// seafPreset seaf 智能体平台：component 命名空间的四类组件数据源。
// k8s Secret abop-secrets envFrom 注入 Pod 环境变量后，${VAR} 展开取值。
// （im 平台后续接入时在此注册新的 preset 函数。）
//
// 地址用 ClusterIP 而非 Service DNS：工具也支持在宿主机（master 节点）
// 执行，宿主机不在集群 DNS（coredns）里解析不了 *.svc 域名，但 calico
// 路由可达 ClusterIP；单机集群 IP 固定稳定。集群扩多节点后如需 Service
// DNS，把 Host/Addresses 改回 *.component.svc 即可（Pod 内两种都通）。
func seafPreset() Preset {
	p := Preset{
		Description: "seaf 智能体平台（component 命名空间：mysql/mongo/redis/es）",
		RequiredEnv: []string{"MYSQL_USER", "MYSQL_PASSWORD", "MONGODB_USERNAME", "MONGODB_PASSWORD", "REDIS_PASSWORD", "ELASTIC_PASSWORD"},
		// 凭据兜底通道：环境变量缺失时经 kubectl 从对应 Secret 读取。
		// 注意 ES 密码在 global-secrets/elastic-password（abop-secrets 里的
		// ELASTICSEARCH_PASSWORD 与实际不符——ES 实际是 8.17.0，密码以
		// StatefulSet 注入的 ELASTIC_PASSWORD 为准）。
		SecretRefs: map[string]SecretRef{
			"MYSQL_USER":             {Namespace: "component", Name: "abop-secrets", Key: "MYSQL_USER"},
			"MYSQL_PASSWORD":         {Namespace: "component", Name: "abop-secrets", Key: "MYSQL_PASSWORD"},
			"MONGODB_USERNAME":       {Namespace: "component", Name: "abop-secrets", Key: "MONGODB_USERNAME"},
			"MONGODB_PASSWORD":       {Namespace: "component", Name: "abop-secrets", Key: "MONGODB_PASSWORD"},
			"REDIS_PASSWORD":         {Namespace: "component", Name: "abop-secrets", Key: "REDIS_PASSWORD"},
			"ELASTIC_PASSWORD":       {Namespace: "component", Name: "global-secrets", Key: "elastic-password"},
		},
	}
	p.Sources = []config.DataSource{
			{
				Name: "seaf-mysql",
				Type: "mysql",
				Host: "10.96.102.94", // agent-mysql.component.svc
				Port: 3306,
				User: "${MYSQL_USER}",
				// 密码经 ${VAR} 展开：环境变量缺失在配置校验阶段报错
				Password:        "${MYSQL_PASSWORD}",
				IncludeDatabases: []string{`^agent2_prd$`},
			},
			{
				Name: "seaf-mongo",
				Type: "mongo",
				Host: "10.103.156.82", // agent-mongo.component.svc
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
				Host: "10.109.145.103", // agent-redis.component.svc
				Port: 6379,
				Password: "${REDIS_PASSWORD}",
				// DB nil = 未配置 → 默认 -1 遍历所有 db（§5.1）
			},
			{
				Name: "seaf-es",
				Type: "es",
				Addresses: []string{"http://10.97.149.0:9200"}, // zsk-elasticsearch.component.svc
				// 实际为 ES 8.17.0（非 7.16.2）；用户名固定 elastic，
				// 密码取 StatefulSet 真实注入的 ELASTIC_PASSWORD
				User: "elastic",
				Password: "${ELASTIC_PASSWORD}",
				ExcludeIndices: []string{`^\..*`},
			},
		}
	return p
}
