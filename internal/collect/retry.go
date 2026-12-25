// withRetry 连接建立类操作的统一重试（§2.6 重试策略）：
// 网络瞬断（连接重置、dial timeout、临时不可达）默认 3 次尝试、100ms/200ms
// 指数退避；超时类（context.DeadlineExceeded）与权限/语法/认证类错误不重试
// （重试无意义且会拖长失败反馈）。采集查询本身不重试。
package collect

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// RetryPolicy 连接建立重试参数（§2.6：默认 3 次尝试、100ms/200ms 退避）。
type RetryPolicy struct {
	Attempts int           // 总尝试次数（含首次）
	BaseWait time.Duration // 首次退避时长，逐次翻倍
}

// DefaultRetryPolicy §2.6 默认策略。
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{Attempts: 3, BaseWait: 100 * time.Millisecond}
}

// HTTPStatusError 带结构化 HTTP 状态码的错误（es 包的 do() 在 res.IsError()
// 时返回），重试判定按整数状态码比较而非错误文本子串匹配——子串匹配会把
// 端口号/文档数等文本中任意 "502"/"503"/"504" 误判为可重试。
type HTTPStatusError struct {
	Code int
	Body string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("es %d: %s", e.Code, e.Body)
}

// WithRetry 对 fn（连接建立/Ping 类操作）按策略重试。
// 可重试的瞬断错误之间按 BaseWait 翻倍退避；ctx 取消立即终止。
func WithRetry(ctx context.Context, policy RetryPolicy, fn func() error) error {
	if policy.Attempts <= 0 {
		policy = DefaultRetryPolicy()
	}
	var lastErr error
	wait := policy.BaseWait
	for attempt := 0; attempt < policy.Attempts; attempt++ {
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if !isRetryableConnErr(lastErr) {
			return lastErr
		}
		// 最后一次失败不再等待
		if attempt == policy.Attempts-1 {
			break
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		wait *= 2
	}
	return lastErr
}

// isRetryableConnErr 判断是否连接建立类瞬断错误（§2.6）。
// ctx 主动制造的超时、权限/认证/语法类不重试。
func isRetryableConnErr(err error) bool {
	if err == nil {
		return false
	}
	// 调用方 ctx 超时语义不被重试放大（主动制造的超时非瞬断）
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	// 网络层瞬断：连接拒绝/重置、无路由、主机不可达、临时解析失败等
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			// OS 层 connect i/o timeout（网络抖动）属 §2.6 明确可重试的
			// dial timeout；ctx 主动超时已被上方分支拦截，此处 Timeout()
			// 为 true 的剩余场景（典型 dial i/o timeout）按瞬断处理
			return true
		}
		var opErr *net.OpError
		if errors.As(err, &opErr) {
			msg := opErr.Err.Error()
			for _, s := range []string{
				"connection refused", "connection reset", "broken pipe",
				"no route to host", "host unreachable", "network unreachable",
				"no such host", "server misbehaving",
			} {
				if strings.Contains(msg, s) {
					return true
				}
			}
			return false
		}
		return true
	}
	// 驱动层瞬断：driver.ErrBadConn（连接池坏连接，重试即恢复）
	if errors.Is(err, driver.ErrBadConn) {
		return true
	}
	// HTTP 层瞬断（ES）：按结构化状态码判断
	var httpErr *HTTPStatusError
	if errors.As(err, &httpErr) {
		return httpErr.Code == 502 || httpErr.Code == 503 || httpErr.Code == 504
	}
	return false
}
