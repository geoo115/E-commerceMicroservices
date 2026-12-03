package middleware

import (
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

// CircuitState represents the three states of a circuit breaker.
type CircuitState int

const (
	StateClosed   CircuitState = 0
	StateOpen     CircuitState = 1
	StateHalfOpen CircuitState = 2
)

var (
	cbMetricOnce sync.Once
	cbStateGauge *prometheus.GaugeVec
)

func initCBMetric() {
	cbMetricOnce.Do(func() {
		cbStateGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gateway_circuit_breaker_state",
			Help: "Current state of the API gateway circuit breaker (0=closed, 1=open, 2=half-open).",
		}, []string{"name"})
		prometheus.MustRegister(cbStateGauge)
	})
}

// CircuitBreaker protects downstream microservices from cascading failure.
// After failureThreshold consecutive 5xx responses, it opens for openTimeout
// and fails fast with HTTP 503. Once openTimeout elapses, a single probe
// request is allowed in Half-Open state to verify recovery.
type CircuitBreaker struct {
	name             string
	mu               sync.Mutex
	state            CircuitState
	failures         int
	failureThreshold int
	openTimeout      time.Duration
	openedAt         time.Time
	halfOpenInFlight bool
	now              func() time.Time
}

// NewCircuitBreaker constructs a named circuit breaker.
func NewCircuitBreaker(name string, failureThreshold int, openTimeout time.Duration) *CircuitBreaker {
	initCBMetric()
	if name == "" {
		name = "default"
	}
	if failureThreshold <= 0 {
		failureThreshold = 5
	}
	if openTimeout <= 0 {
		openTimeout = 15 * time.Second
	}
	cb := &CircuitBreaker{
		name:             name,
		state:            StateClosed,
		failureThreshold: failureThreshold,
		openTimeout:      openTimeout,
		now:              time.Now,
	}
	cbStateGauge.WithLabelValues(name).Set(float64(StateClosed))
	return cb
}

// State returns the current state (for observability and testing).
func (cb *CircuitBreaker) State() CircuitState {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.state
}

// Middleware rejects requests with 503 while the circuit is Open.
func (cb *CircuitBreaker) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		isProbe, allowed := cb.beforeRequest()
		if !allowed {
			c.Header("X-Circuit-Breaker", "open")
			c.Header("Retry-After", "15")
			abort(c, http.StatusServiceUnavailable, "CIRCUIT_OPEN", "upstream service temporarily unavailable (circuit open)")
			return
		}

		c.Next()

		status := c.Writer.Status()
		failed := status >= http.StatusInternalServerError && status != http.StatusNotImplemented
		cb.afterRequest(isProbe, failed)
	}
}

func (cb *CircuitBreaker) beforeRequest() (isProbe bool, allowed bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	switch cb.state {
	case StateClosed:
		return false, true
	case StateOpen:
		if cb.now().Sub(cb.openedAt) >= cb.openTimeout {
			cb.setStateLocked(StateHalfOpen)
			cb.halfOpenInFlight = true
			return true, true
		}
		return false, false
	case StateHalfOpen:
		// Allow only one probe request at a time while half-open.
		if !cb.halfOpenInFlight {
			cb.halfOpenInFlight = true
			return true, true
		}
		return false, false
	default:
		return false, true
	}
}

func (cb *CircuitBreaker) afterRequest(isProbe bool, failed bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if isProbe {
		cb.halfOpenInFlight = false
		if failed {
			cb.openedAt = cb.now()
			cb.setStateLocked(StateOpen)
			return
		}
		cb.failures = 0
		cb.setStateLocked(StateClosed)
		return
	}

	if failed {
		cb.failures++
		if cb.failures >= cb.failureThreshold && cb.state == StateClosed {
			cb.openedAt = cb.now()
			cb.setStateLocked(StateOpen)
		}
	} else if cb.state == StateClosed {
		cb.failures = 0
	}
}

func (cb *CircuitBreaker) setStateLocked(next CircuitState) {
	cb.state = next
	cbStateGauge.WithLabelValues(cb.name).Set(float64(next))
}
