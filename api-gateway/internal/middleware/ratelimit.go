package middleware

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"golang.org/x/time/rate"
)

// rateLimitLua atomically increments a per-IP counter and sets its TTL on first
// hit so a gateway crash between INCR and EXPIRE can never leak permanent keys.
var rateLimitLua = redis.NewScript(`
local current = redis.call("INCR", KEYS[1])
if current == 1 then
  redis.call("EXPIRE", KEYS[1], ARGV[1])
end
return current
`)

// RateLimiter protects sensitive endpoints (login, signup, verification) from
// brute force. When REDIS_ADDR is configured (multi-replica Kubernetes), all
// gateway replicas share one atomic Redis Lua counter; otherwise it falls back
// to an in-memory per-IP token bucket (for unit tests / local runs).
type RateLimiter struct {
	mu        sync.Mutex
	clients   map[string]*client
	limit     rate.Limit
	perMinute int
	burst     int
	lastScan  time.Time
	rdb       *redis.Client
}

type client struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// NewRateLimiter allows perMinute requests per minute per IP, with bursts of burst.
func NewRateLimiter(perMinute, burst int) *RateLimiter {
	rl := &RateLimiter{
		clients:   make(map[string]*client),
		limit:     rate.Limit(float64(perMinute) / 60),
		perMinute: perMinute,
		burst:     burst,
		lastScan:  time.Now(),
	}
	if addr := strings.TrimSpace(os.Getenv("REDIS_ADDR")); addr != "" {
		rl.rdb = redis.NewClient(&redis.Options{
			Addr:         addr,
			DialTimeout:  500 * time.Millisecond,
			ReadTimeout:  500 * time.Millisecond,
			WriteTimeout: 500 * time.Millisecond,
		})
	}
	return rl
}

// Middleware rejects requests over the limit with 429.
func (r *RateLimiter) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !r.allow(c.Request.Context(), c.ClientIP()) {
			c.Header("Retry-After", "60")
			abort(c, http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "too many requests, slow down")
			return
		}
		c.Next()
	}
}

func (r *RateLimiter) allow(ctx context.Context, ip string) bool {
	if r.rdb != nil {
		count, err := rateLimitLua.Run(ctx, r.rdb, []string{"rl:auth:" + ip}, 60).Int()
		if err == nil {
			return count <= r.perMinute
		}
		// If Redis is temporarily unreachable, fall back to in-memory limiter.
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	if now.Sub(r.lastScan) > time.Minute { // drop idle clients so the map does not grow forever
		for k, cl := range r.clients {
			if now.Sub(cl.lastSeen) > 10*time.Minute {
				delete(r.clients, k)
			}
		}
		r.lastScan = now
	}

	cl, ok := r.clients[ip]
	if !ok {
		cl = &client{limiter: rate.NewLimiter(r.limit, r.burst)}
		r.clients[ip] = cl
	}
	cl.lastSeen = now
	return cl.limiter.Allow()
}
