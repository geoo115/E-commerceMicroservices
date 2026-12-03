package middleware

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func TestIdempotencyReplaysCachedResponse(t *testing.T) {
	t.Setenv("REDIS_ADDR", "") // exercise in-memory path in unit test

	im := NewIdempotency()
	var calls atomic.Int32

	r := gin.New()
	r.POST("/orders", im.Middleware(), func(c *gin.Context) {
		n := calls.Add(1)
		c.JSON(http.StatusCreated, gin.H{"order_id": 42, "call": n})
	})

	// First request executes the handler.
	req1 := httptest.NewRequest(http.MethodPost, "/orders", nil)
	req1.Header.Set("Idempotency-Key", "order-retry-123")
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, req1)

	if w1.Code != http.StatusCreated {
		t.Fatalf("first request status = %d, want 201", w1.Code)
	}
	if w1.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("first request should not have Idempotency-Replayed header")
	}

	// Second request with the same key replays the cached response without running handler again.
	req2 := httptest.NewRequest(http.MethodPost, "/orders", nil)
	req2.Header.Set("Idempotency-Key", "order-retry-123")
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)

	if w2.Code != http.StatusCreated {
		t.Fatalf("replay status = %d, want 201", w2.Code)
	}
	if w2.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("expected Idempotency-Replayed=true, got %q", w2.Header().Get("Idempotency-Replayed"))
	}
	if w2.Body.String() != w1.Body.String() {
		t.Fatalf("replay body = %s, want %s", w2.Body.String(), w1.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("handler executed %d times, want 1", calls.Load())
	}
}

func TestIdempotencyDoesNotCache5xx(t *testing.T) {
	t.Setenv("REDIS_ADDR", "")

	im := NewIdempotency()
	var calls atomic.Int32

	r := gin.New()
	r.POST("/orders", im.Middleware(), func(c *gin.Context) {
		if calls.Add(1) == 1 {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "boom"})
			return
		}
		c.JSON(http.StatusCreated, gin.H{"order_id": 99})
	})

	for i, want := range []int{http.StatusInternalServerError, http.StatusCreated} {
		req := httptest.NewRequest(http.MethodPost, "/orders", nil)
		req.Header.Set("Idempotency-Key", "retry-after-500")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("attempt %d status = %d, want %d", i+1, w.Code, want)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("handler executed %d times, want 2 (5xx must not be cached)", calls.Load())
	}
}

func TestCircuitBreakerTransitions(t *testing.T) {
	now := time.Now()
	cb := NewCircuitBreaker("test-cb", 3, 10*time.Second)
	cb.now = func() time.Time { return now }

	var fail atomic.Bool
	fail.Store(true)

	r := gin.New()
	r.GET("/ping", cb.Middleware(), func(c *gin.Context) {
		if fail.Load() {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "downstream down"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// 3 consecutive 500s open the circuit.
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ping", nil))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("failure %d status = %d, want 500", i+1, w.Code)
		}
	}
	if cb.State() != StateOpen {
		t.Fatalf("state = %v, want StateOpen", cb.State())
	}

	// Next request fails fast with 503 + X-Circuit-Breaker: open.
	wOpen := httptest.NewRecorder()
	r.ServeHTTP(wOpen, httptest.NewRequest(http.MethodGet, "/ping", nil))
	if wOpen.Code != http.StatusServiceUnavailable {
		t.Fatalf("open circuit status = %d, want 503", wOpen.Code)
	}
	if wOpen.Header().Get("X-Circuit-Breaker") != "open" {
		t.Fatalf("expected X-Circuit-Breaker=open header")
	}

	// Advance clock past openTimeout -> Half-Open probe succeeds -> StateClosed.
	now = now.Add(11 * time.Second)
	fail.Store(false)

	wProbe := httptest.NewRecorder()
	r.ServeHTTP(wProbe, httptest.NewRequest(http.MethodGet, "/ping", nil))
	if wProbe.Code != http.StatusOK {
		t.Fatalf("probe status = %d, want 200", wProbe.Code)
	}
	if cb.State() != StateClosed {
		t.Fatalf("state after successful probe = %v, want StateClosed", cb.State())
	}
}
