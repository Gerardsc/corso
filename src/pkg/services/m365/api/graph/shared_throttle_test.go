package graph

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	khttp "github.com/microsoft/kiota-http-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/Gerardsc/corso/src/internal/tester"
	"github.com/Gerardsc/corso/src/pkg/count"
)

type SharedThrottleUnitSuite struct {
	tester.Suite
}

func TestSharedThrottleUnitSuite(t *testing.T) {
	suite.Run(t, &SharedThrottleUnitSuite{Suite: tester.NewUnitSuite(t)})
}

// middlewaresFor builds the kiota middleware chain a client built with opts
// would get, and returns the concurrency limiter and fence installed in it.
func middlewaresFor(
	t *testing.T,
	opts ...Option,
) (*concurrencyLimiterMiddleware, *timedFence) {
	t.Helper()

	cc := populateConfig(opts...)
	mws := kiotaMiddlewares(nil, cc, count.New())

	var fence *timedFence

	for _, mw := range mws {
		if th, ok := mw.(*throttlingMiddleware); ok {
			fence = th.tf
		}
	}

	require.NotNil(t, cc.installedConcurrencyLimiter, "limiter installed")
	require.NotNil(t, fence, "throttling middleware installed")

	return cc.installedConcurrencyLimiter, fence
}

// TestShareThrottle_SameLimiterAndFence pins the wiring: clients built with
// the same SharedThrottle get one semaphore and one Retry-After fence, and
// clients without one keep their own.
func (suite *SharedThrottleUnitSuite) TestShareThrottle_SameLimiterAndFence() {
	t := suite.T()

	st := NewSharedThrottle()

	l1, f1 := middlewaresFor(t, ConcurrencyLimit(3), ShareThrottle(st))
	l2, f2 := middlewaresFor(t, ConcurrencyLimit(3), NoTimeout(), ShareThrottle(st))

	assert.Same(t, l1, l2, "shared limiter")
	assert.Same(t, f1, f2, "shared fence")
	assert.Equal(t, 3, cap(l1.semaphore), "capacity taken from the first client")

	l3, f3 := middlewaresFor(t, ConcurrencyLimit(3))
	assert.NotSame(t, l1, l3, "a client without ShareThrottle has its own limiter")
	assert.NotSame(t, f1, f3, "a client without ShareThrottle has its own fence")

	other := NewSharedThrottle()
	l4, _ := middlewaresFor(t, ShareThrottle(other))
	assert.NotSame(t, l1, l4, "two SharedThrottles do not share")
}

// TestShareThrottle_NeverMoreThanCapacityInFlight sends many requests through
// two clients that share a throttle - like api.Client's Stable and LargeItem -
// to a server that, like Exchange, rejects anything above 4 concurrent
// requests.  Together they must never exceed it.
func (suite *SharedThrottleUnitSuite) TestShareThrottle_NeverMoreThanCapacityInFlight() {
	t := suite.T()

	const limit = 4

	var (
		inFlight, peak, rejected atomic.Int32
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)

		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}

		if n > limit {
			rejected.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)

			return
		}

		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	st := NewSharedThrottle()
	l1, _ := middlewaresFor(t, ConcurrencyLimit(limit), ShareThrottle(st))
	l2, _ := middlewaresFor(t, ConcurrencyLimit(limit), ShareThrottle(st))

	stable := khttp.GetDefaultClient(l1)
	large := khttp.GetDefaultClient(l2)

	var wg sync.WaitGroup

	for i := 0; i < 40; i++ {
		wg.Add(1)

		go func(c *http.Client) {
			defer wg.Done()

			resp, err := c.Get(ts.URL)
			if !assert.NoError(t, err) {
				return
			}

			resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		}([]*http.Client{stable, large}[i%2])
	}

	wg.Wait()

	assert.LessOrEqual(t, peak.Load(), int32(limit), "peak concurrent requests")
	assert.Zero(t, rejected.Load(), "requests rejected for concurrency")
}

// TestShareThrottle_RetryAfterPausesEveryClient checks that a 429 with
// Retry-After seen by one client also holds back the other clients sharing
// the throttle, instead of letting them keep hitting the throttled mailbox.
func (suite *SharedThrottleUnitSuite) TestShareThrottle_RetryAfterPausesEveryClient() {
	t := suite.T()

	st := NewSharedThrottle()
	_, f1 := middlewaresFor(t, ShareThrottle(st))
	_, f2 := middlewaresFor(t, ShareThrottle(st))

	throttler := &throttlingMiddleware{tf: f1, counter: count.New()}

	resp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{retryAfterHeader: []string{"1"}},
	}

	req := httptest.NewRequest(http.MethodGet, "http://example.invalid", nil)
	_, err := throttler.Intercept(mockPipeline{resp: resp}, 0, req)
	require.NoError(t, err)

	start := time.Now()
	require.NoError(t, f2.Block(req.Context()))

	assert.GreaterOrEqual(t, time.Since(start), 900*time.Millisecond,
		"the other client waited for the Retry-After fence")
}
