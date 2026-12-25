package collect

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

// 瞬断错误重试后成功（§2.6：连接建立类默认 3 次尝试）
func TestWithRetryTransient(t *testing.T) {
	attempts := 0
	transient := &net.OpError{Op: "dial", Err: errors.New("connection reset by peer")}
	err := WithRetry(context.Background(), RetryPolicy{Attempts: 3, BaseWait: time.Millisecond}, func() error {
		attempts++
		if attempts < 3 {
			return transient
		}
		return nil
	})
	if err != nil {
		t.Fatalf("transient should recover: %v", err)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
}

// 超时类不重试（§2.6：context.DeadlineExceeded 直接失败）
func TestWithRetryDeadlineNotRetried(t *testing.T) {
	attempts := 0
	err := WithRetry(context.Background(), RetryPolicy{Attempts: 3, BaseWait: time.Millisecond}, func() error {
		attempts++
		return context.DeadlineExceeded
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want DeadlineExceeded, got %v", err)
	}
	if attempts != 1 {
		t.Errorf("deadline errors must not retry, attempts = %d", attempts)
	}
}

// 权限/认证类错误不重试
func TestWithRetryAuthNotRetried(t *testing.T) {
	attempts := 0
	authErr := errors.New("Access denied for user 'x'@'%' (using password: YES)")
	err := WithRetry(context.Background(), RetryPolicy{Attempts: 3, BaseWait: time.Millisecond}, func() error {
		attempts++
		return authErr
	})
	if !errors.Is(err, authErr) || attempts != 1 {
		t.Errorf("auth errors must not retry: attempts=%d err=%v", attempts, err)
	}
}

// 重试耗尽后返回最后一次错误
func TestWithRetryExhausted(t *testing.T) {
	attempts := 0
	transient := &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	err := WithRetry(context.Background(), RetryPolicy{Attempts: 3, BaseWait: time.Millisecond}, func() error {
		attempts++
		return transient
	})
	if !errors.Is(err, transient) {
		t.Fatalf("want last transient err, got %v", err)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
}
