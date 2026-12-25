package config

import (
	"fmt"
	"os"
	"regexp"
)

// envPattern 匹配 ${VAR} 与 ${VAR:-default}（default 可为空串）。
// groups[1]=VAR 名，groups[2] 参与匹配与否区分「有 :- 默认子句」。
var envPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// ExpandEnv 对配置文本做 ${VAR} 占位符展开。
// 支持 ${VAR} 与 ${VAR:-default}（含显式空默认 ${VAR:-}，展开为空串）；
// VAR 未设置且无默认子句时报错（不静默替换空串）。
func ExpandEnv(s string) (string, error) {
	var missing []string
	out := envPattern.ReplaceAllStringFunc(s, func(m string) string {
		groups := envPattern.FindStringSubmatch(m)
		name, def := groups[1], groups[2]
		if v, ok := os.LookupEnv(name); ok {
			// bash 语义：带 :- 默认子句时「空值」也回落 default（${VAR-def}
			// 才是仅 unset 取代）；无默认子句时空串原样返回
			if v != "" || !hasDefaultForm(m) {
				return v
			}
			return def
		}
		if hasDefaultForm(m) {
			return def
		}
		missing = append(missing, name)
		return m
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("config: 环境变量未设置且无默认值: %v", missing)
	}
	return out, nil
}

// hasDefaultForm 判断占位符是否带 :- 默认值语法（${VAR:-} 也算）。
func hasDefaultForm(m string) bool {
	// 第二捕获组参与匹配（FindStringSubmatchIndex 中 start != -1）即存在默认子句，
	// 与默认值是否为空串无关（idx[4]:idx[5] 为默认值跨度）
	idx := envPattern.FindStringSubmatchIndex(m)
	return len(idx) > 5 && idx[4] >= 0
}

// RedactURL 将连接串 URL 中的密码段替换为 ***，保留 user/host/port 与 query。
// 非 URL 形态的输入原样返回。
func RedactURL(raw string) string {
	schemeEnd := -1
	for i := 0; i+2 < len(raw); i++ {
		if raw[i] == ':' && raw[i+1] == '/' && raw[i+2] == '/' {
			schemeEnd = i
			break
		}
	}
	if schemeEnd < 0 {
		return raw
	}
	rest := raw[schemeEnd+3:]
	at := -1
	for i := 0; i < len(rest); i++ {
		if rest[i] == '@' {
			at = i
			break
		}
	}
	if at < 0 {
		return raw
	}
	creds := rest[:at]
	colon := -1
	for i := 0; i < len(creds); i++ {
		if creds[i] == ':' {
			colon = i
			break
		}
	}
	if colon < 0 {
		return raw // user@host 形式无密码
	}
	return raw[:schemeEnd+3] + creds[:colon] + ":***@" + rest[at+1:]
}
