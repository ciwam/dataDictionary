// Package filter 编译 include/exclude 正则，提供库/表两级匹配。
package filter

import (
	"regexp"
)

// builtinSkipDatabases 各数据源内置跳过的系统库名。
var builtinSkipDatabases = map[string]bool{
	"information_schema": true,
	"mysql":              true,
	"performance_schema": true,
	"sys":                true,
	"admin":              true,
	"local":              true,
	"config":             true,
}

// Filter 承载数据源的 include/exclude 正则（已编译）。
type Filter struct {
	IncludeDatabases []*regexp.Regexp
	ExcludeDatabases []*regexp.Regexp
	IncludeTables    []*regexp.Regexp
	ExcludeTables    []*regexp.Regexp
}

// Compile 编译正则列表；非法正则返回错误（配置阶段暴露，不静默失效）。
func Compile(includeDB, excludeDB, includeTable, excludeTable []string) (*Filter, error) {
	f := &Filter{}
	var err error
	if f.IncludeDatabases, err = compileAll(includeDB); err != nil {
		return nil, err
	}
	if f.ExcludeDatabases, err = compileAll(excludeDB); err != nil {
		return nil, err
	}
	if f.IncludeTables, err = compileAll(includeTable); err != nil {
		return nil, err
	}
	if f.ExcludeTables, err = compileAll(excludeTable); err != nil {
		return nil, err
	}
	return f, nil
}

func compileAll(patterns []string) ([]*regexp.Regexp, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, err
		}
		out = append(out, re)
	}
	return out, nil
}

func matchAny(res []*regexp.Regexp, name string) bool {
	for _, re := range res {
		if re.MatchString(name) {
			return true
		}
	}
	return false
}

// MatchDatabase 库级匹配。显式 include 非空时是白名单语义：未命中任何 include
// 直接排除，命中后再看 exclude（内置系统库跳过在 include 命中时不再生效）。
func (f *Filter) MatchDatabase(name string) bool {
	if f == nil {
		return !builtinSkipDatabases[name]
	}
	if len(f.IncludeDatabases) > 0 {
		if !matchAny(f.IncludeDatabases, name) {
			return false
		}
		return !matchAny(f.ExcludeDatabases, name)
	}
	if builtinSkipDatabases[name] {
		return false
	}
	return !matchAny(f.ExcludeDatabases, name)
}

// MatchTable 表级匹配（同样显式 include 白名单优先、exclude 兜底）。
func (f *Filter) MatchTable(db, table string) bool {
	if f == nil {
		return true
	}
	if len(f.IncludeTables) > 0 {
		if !matchAny(f.IncludeTables, table) {
			return false
		}
		return !matchAny(f.ExcludeTables, table)
	}
	return !matchAny(f.ExcludeTables, table)
}
