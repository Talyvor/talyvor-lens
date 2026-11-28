package ratelimit

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// blackholeRedis accepts connections and never answers, as a Redis host that stopped responding does: a
// client with no deadline of its own waits out its read timeout and retries on every call.
func blackholeRedis(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	return ln.Addr().String()
}

// B50.64: with Redis unreachable a request is answered within a second, not after the client's own timeouts
// and retries, and the in-memory fallback still refuses the caller over its limit.
func TestCheck_RedisUnreachableAnswersWithinASecond(t *testing.T) {
	rc := redis.NewClient(&redis.Options{Addr: blackholeRedis(t)}) // the client's defaults, as in production
	t.Cleanup(func() { _ = rc.Close() })
	limiter := New(rc, []RateRule{{RequestsPerSecond: 1000, RequestsPerMinute: 3, RequestsPerHour: 1000}})

	done := make(chan []RateLimitResult, 1)
	start := time.Now()
	go func() {
		var rs []RateLimitResult
		for i := 0; i < 4; i++ {
			rs = append(rs, limiter.Check(context.Background(), "ws-hang", "key-hang"))
		}
		done <- rs
	}()
	select {
	case rs := <-done:
		for i, r := range rs[:3] {
			if !r.Allowed {
				t.Errorf("call %d refused under the limit: %+v", i+1, r)
			}
		}
		if rs[3].Allowed || rs[3].LimitType != "minute" {
			t.Errorf("4th call = %+v; want refused by the per-minute window", rs[3])
		}
		if took := time.Since(start); took >= time.Second {
			t.Errorf("4 checks took %v with Redis unreachable; want under 1s", took)
		}
	case <-time.After(time.Second):
		t.Fatal("4 checks with Redis unreachable did not answer within 1s")
	}
}

// B50.64: a failed Redis call opens the breaker, so the next requests count in memory without trying Redis;
// after the cooldown one request tries Redis again, and when it answers the limits come from Redis again.
func TestCheck_BreakerOpensWhileRedisIsDownAndClosesWhenItAnswers(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = rc.Close() })
	limiter := New(rc, []RateRule{{RequestsPerMinute: 5}})
	limiter.breakerCooldown = 200 * time.Millisecond
	ctx := context.Background()
	const key = "lens:rl:ws-b:key-b:minute"

	mr.Close()
	limiter.Check(ctx, "ws-b", "key-b") // fails on Redis: opens the breaker
	if err := mr.Restart(); err != nil {
		t.Fatalf("restart: %v", err)
	}
	limiter.Check(ctx, "ws-b", "key-b")
	if mr.Exists(key) {
		t.Fatal("a check while the breaker is open reached Redis; want it counted in memory")
	}

	time.Sleep(250 * time.Millisecond)
	limiter.Check(ctx, "ws-b", "key-b") // the probe: Redis answers, the breaker closes
	if got, _ := mr.Get(key); got != "1" {
		t.Fatalf("Redis count after the cooldown = %q; want 1 (the probe reached Redis)", got)
	}
	if err := mr.Set(key, "5"); err != nil {
		t.Fatalf("set: %v", err)
	}
	if r := limiter.Check(ctx, "ws-b", "key-b"); r.Allowed {
		t.Errorf("check with Redis at the limit = %+v; want refused, the limit read from Redis", r)
	}
}
