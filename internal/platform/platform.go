// Package platform 内置平台数据源预设：按 --platform <name> 一键采集，
// 无需配置文件。密码不写死在代码里——运行时从 Pod 环境变量读取
//（部署时通过 k8s Secret envFrom 注入，如 abop-secrets）。
package platform

import (
	"fmt"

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
	return Preset{
		Description: "seaf 智能体平台（component 命名空间：mysql/mongo/redis/es）",
		RequiredEnv: []string{"MYSQL_USER", "MYSQL_PASSWORD", "MONGODB_USERNAME", "MONGODB_PASSWORD", "REDIS_PASSWORD", "ELASTICSEARCH_USERNAME", "ELASTICSEARCH_PASSWORD"},
		Sources: []config.DataSource{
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
				User: "${ELASTICSEARCH_USERNAME}",
				Password: "${ELASTICSEARCH_PASSWORD}",
				ExcludeIndices: []string{`^\..*`},
			},
		},
	}
}
