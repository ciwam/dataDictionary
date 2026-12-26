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

// Preset 一个平台的内置数据源清单。
type Preset struct {
	// Description 平台说明（帮助信息展示）
	Description string
	// Sources 数据源列表（连接地址为 k8s 集群内 Service DNS；
	// 密码字段引用环境变量占位符，由 config.Load 的 ${VAR} 展开读取）
	Sources []config.DataSource
	// RequiredEnv 运行所需的环境变量清单（缺失时给出明确提示）
	RequiredEnv []string
	// Secret 凭据所在 k8s Secret：环境变量缺失时自动经 kubectl 从这里取值
	//（master 节点宿主机有 kubectl 与权限；Pod 内通常已有 envFrom 注入，
	// 此通道作为兜底）。
	Secret struct {
		Namespace string
		Name      string
		// Keys 环境变量名 -> Secret 键名
		Keys map[string]string
	}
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
	if p.Secret.Name == "" {
		return fmt.Errorf("环境变量缺失且无 Secret 兜底配置: %v", missing)
	}
	// kubectl 可用性检查
	if _, err := exec.LookPath("kubectl"); err != nil {
		return fmt.Errorf("环境变量 %v 缺失，且本机无 kubectl 无法从 Secret %s/%s 兜底读取", missing, p.Secret.Namespace, p.Secret.Name)
	}
	for _, env := range missing {
		key := env
		if k, ok := p.Secret.Keys[env]; ok {
			key = k
		}
		val, err := readSecretKey(p.Secret.Namespace, p.Secret.Name, key)
		if err != nil {
			return fmt.Errorf("从 Secret %s/%s 读取 %s 失败: %w", p.Secret.Namespace, p.Secret.Name, key, err)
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
		RequiredEnv: []string{"MYSQL_USER", "MYSQL_PASSWORD", "MONGODB_USERNAME", "MONGODB_PASSWORD", "REDIS_PASSWORD"},
		// 凭据兜底通道：环境变量缺失时经 kubectl 从该 Secret 读取（§下 fetchMissing）
	}
	p.Secret.Namespace = "component"
	p.Secret.Name = "abop-secrets"
	p.Secret.Keys = map[string]string{
		"MYSQL_USER":             "MYSQL_USER",
		"MYSQL_PASSWORD":         "MYSQL_PASSWORD",
		"MONGODB_USERNAME":       "MONGODB_USERNAME",
		"MONGODB_PASSWORD":       "MONGODB_PASSWORD",
		"REDIS_PASSWORD":         "REDIS_PASSWORD",
		// ES 未开认证（ELASTICSEARCH_ENABLE_SECURITY=false），无需凭据；
		// 开启后补 ELASTICSEARCH_USERNAME/ELASTICSEARCH_PASSWORD 两键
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
				// 该集群 ELASTICSEARCH_ENABLE_SECURITY=false（abop-secrets），
				// 未开认证；带 Basic Auth 头反而被 401 拒绝，故不填 User/Password。
				// 未来开启 security 后补上：User: "${ELASTICSEARCH_USERNAME}",
				// Password: "${ELASTICSEARCH_PASSWORD}"
				ExcludeIndices: []string{`^\..*`},
			},
		}
	return p
}
