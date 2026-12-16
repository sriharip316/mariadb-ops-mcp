package guardrails

import (
	"fmt"
	"sync"

	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
)

// ConcurrencyLimiter enforces non-blocking global and per-deployment in-flight caps (§4.2).
type ConcurrencyLimiter struct {
	mu            sync.Mutex
	maxGlobal     int
	maxPerDeploy  int
	globalCount   int
	perDeployment map[string]int
	metrics       *metrics.Metrics
}

// NewConcurrencyLimiter creates a limiter with global and per-deployment caps.
func NewConcurrencyLimiter(maxGlobal, maxPerDeploy int, m *metrics.Metrics) *ConcurrencyLimiter {
	if maxGlobal <= 0 {
		maxGlobal = 8
	}
	if maxPerDeploy <= 0 {
		maxPerDeploy = 2
	}
	return &ConcurrencyLimiter{
		maxGlobal:     maxGlobal,
		maxPerDeploy:  maxPerDeploy,
		perDeployment: make(map[string]int),
		metrics:       m,
	}
}

// Acquire attempts a non-blocking slot acquisition for deployment, returning SERVER_BUSY if full.
func (l *ConcurrencyLimiter) Acquire(deployment string) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.globalCount >= l.maxGlobal {
		return nil, envelope.NewToolError(
			envelope.ErrServerBusy,
			fmt.Sprintf("global in-flight command limit (%d) reached", l.maxGlobal),
			nil,
		)
	}
	if deployment != "" && l.perDeployment[deployment] >= l.maxPerDeploy {
		return nil, envelope.NewToolError(
			envelope.ErrServerBusy,
			fmt.Sprintf("deployment %q in-flight command limit (%d) reached", deployment, l.maxPerDeploy),
			nil,
		)
	}

	l.globalCount++
	if deployment != "" {
		l.perDeployment[deployment]++
	}
	l.metrics.IncInflight()

	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.globalCount--
			if deployment != "" {
				l.perDeployment[deployment]--
				if l.perDeployment[deployment] <= 0 {
					delete(l.perDeployment, deployment)
				}
			}
			l.metrics.DecInflight()
		})
	}, nil
}
