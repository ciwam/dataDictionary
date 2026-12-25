// Package tlsutil 提供四数据源共享的 CA 证书解析与 RootCAs 装配。
// 「PEM 路径或 PEM 内容」二义解析与证书池构造是安全相关逻辑：抽出共享
// 实现，后续修复（如 file:// 前缀、目录加载、PEM 容错）只需改一处，避免
// 四个 source 包各自副本漂移导致数据源间行为不一致。
package tlsutil

import (
	"crypto/x509"
	"fmt"
	"os"
	"strings"
)

// CACertBytes ca_cert 支持「PEM 文件路径或 PEM 内容」二义写法（§7.1 四源通用）。
// 以 "-----BEGIN" 开头按 PEM 内容处理，否则按文件路径读取。
func CACertBytes(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	if strings.HasPrefix(s, "-----BEGIN") {
		return []byte(s), nil
	}
	return os.ReadFile(s)
}

// BuildCertPool 把 PEM 证书装配为 RootCAs 证书池；无有效证书时报错
// （CA 装配失败必须整源失败，不得静默降级 skip-verify——降级后连接照常
// 成功，用户以为启用了 CA 校验，实际服务端身份完全不校验）。
func BuildCertPool(pem []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("ca_cert: 无法解析任何 PEM 证书")
	}
	return pool, nil
}
