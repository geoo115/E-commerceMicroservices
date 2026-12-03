package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const (
	idempotencyHeader   = "Idempotency-Key"
	idempotencyInFlight = "__INFLIGHT__"
	idempotencyLockTTL  = 30 * time.Second
	idempotencyCacheTTL = 24 * time.Hour
	maxIdempotencyKey   = 128
)

type cachedResponse struct {
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	Body        []byte `json:"body"`
}

// Idempotency prevents duplicate state-changing operations (such as double
// orders or double charges) when clients retry due to network timeouts.
// Backed by Redis SET NX across all gateway replicas when REDIS_ADDR is set,
// with an in-memory fallback for unit tests.
type Idempotency struct {
	rdb      *redis.Client
	mu       sync.Mutex
	inMemory map[string]memEntry
}

type memEntry struct {
	inFlight bool
	resp     cachedResponse
	expires  time.Time
}

// NewIdempotency creates an idempotency store using REDIS_ADDR if configured.
func NewIdempotency() *Idempotency {
	im := &Idempotency{
		inMemory: make(map[string]memEntry),
	}
	if addr := strings.TrimSpace(os.Getenv("REDIS_ADDR")); addr != "" {
		im.rdb = redis.NewClient(&redis.Options{
			Addr:         addr,
			DialTimeout:  500 * time.Millisecond,
			ReadTimeout:  500 * time.Millisecond,
			WriteTimeout: 500 * time.Millisecond,
		})
	}
	return im
}

// Middleware enforces Idempotency-Key semantics when the header is provided.
func (im *Idempotency) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		key := strings.TrimSpace(c.GetHeader(idempotencyHeader))
		if key == "" {
			c.Next()
			return
		}
		if len(key) > maxIdempotencyKey {
			abort(c, http.StatusBadRequest, "INVALID_ARGUMENT", "Idempotency-Key must be at most 128 characters")
			return
		}

		storeKey := fmt.Sprintf("idem:%s:%s:u%d:%s", c.Request.Method, c.Request.URL.Path, UserID(c), key)
		ctx := c.Request.Context()

		acquired, existing, inFlight := im.acquire(ctx, storeKey)
		if !acquired {
			if inFlight {
				abort(c, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "a request with this Idempotency-Key is already in progress")
				return
			}
			c.Header("Idempotency-Replayed", "true")
			ct := existing.ContentType
			if ct == "" {
				ct = "application/json; charset=utf-8"
			}
			c.Data(existing.Status, ct, existing.Body)
			c.Abort()
			return
		}

		capture := &bodyCaptureWriter{ResponseWriter: c.Writer}
		c.Writer = capture
		c.Next()

		status := capture.Status()
		// Cache deterministic 2xx/4xx outcomes; release lock on 5xx so clients can retry.
		if status >= 200 && status < 500 {
			im.complete(ctx, storeKey, cachedResponse{
				Status:      status,
				ContentType: capture.Header().Get("Content-Type"),
				Body:        append([]byte(nil), capture.buf.Bytes()...),
			})
		} else {
			im.release(ctx, storeKey)
		}
	}
}

func (im *Idempotency) acquire(ctx context.Context, key string) (acquired bool, cached cachedResponse, inFlight bool) {
	if im.rdb != nil {
		ok, err := im.rdb.SetNX(ctx, key, idempotencyInFlight, idempotencyLockTTL).Result()
		if err == nil {
			if ok {
				return true, cachedResponse{}, false
			}
			val, err := im.rdb.Get(ctx, key).Result()
			if err != nil {
				// Key expired between SetNX and Get; let request proceed.
				return true, cachedResponse{}, false
			}
			if val == idempotencyInFlight {
				return false, cachedResponse{}, true
			}
			var cr cachedResponse
			if json.Unmarshal([]byte(val), &cr) == nil {
				return false, cr, false
			}
			return true, cachedResponse{}, false
		}
		// Redis unreachable: fall through to local memory.
	}

	im.mu.Lock()
	defer im.mu.Unlock()

	now := time.Now()
	if ent, ok := im.inMemory[key]; ok && now.Before(ent.expires) {
		if ent.inFlight {
			return false, cachedResponse{}, true
		}
		return false, ent.resp, false
	}
	im.inMemory[key] = memEntry{
		inFlight: true,
		expires:  now.Add(idempotencyLockTTL),
	}
	return true, cachedResponse{}, false
}

func (im *Idempotency) complete(ctx context.Context, key string, resp cachedResponse) {
	if im.rdb != nil {
		if b, err := json.Marshal(resp); err == nil {
			if err := im.rdb.Set(ctx, key, b, idempotencyCacheTTL).Err(); err == nil {
				return
			}
		}
	}
	im.mu.Lock()
	im.inMemory[key] = memEntry{
		inFlight: false,
		resp:     resp,
		expires:  time.Now().Add(idempotencyCacheTTL),
	}
	im.mu.Unlock()
}

func (im *Idempotency) release(ctx context.Context, key string) {
	if im.rdb != nil {
		_ = im.rdb.Del(ctx, key).Err()
	}
	im.mu.Lock()
	delete(im.inMemory, key)
	im.mu.Unlock()
}

type bodyCaptureWriter struct {
	gin.ResponseWriter
	buf bytes.Buffer
}

func (w *bodyCaptureWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	return w.ResponseWriter.Write(p)
}

func (w *bodyCaptureWriter) WriteString(s string) (int, error) {
	w.buf.WriteString(s)
	return w.ResponseWriter.WriteString(s)
}
