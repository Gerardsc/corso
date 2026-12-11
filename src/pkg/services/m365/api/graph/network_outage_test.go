package graph

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	khttp "github.com/microsoft/kiota-http-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/Gerardsc/corso/src/internal/tester"
)

type NetworkOutageUnitSuite struct {
	tester.Suite
}

func TestNetworkOutageUnitSuite(t *testing.T) {
	suite.Run(t, &NetworkOutageUnitSuite{Suite: tester.NewUnitSuite(t)})
}

// noRoute is the error a request gets when a router on the way drops out,
// wrapped the way net/http hands it to corso.
func noRoute() error {
	return &url.Error{
		Op:  "Get",
		URL: "https://graph.microsoft.com/v1.0/users/u/messages/m",
		Err: &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.EHOSTUNREACH)},
	}
}

func fastPolicy(max time.Duration) outagePolicy {
	p := newOutagePolicy(max)
	p.firstWait = time.Millisecond
	p.maxWait = 5 * time.Millisecond

	return p
}

func (suite *NetworkOutageUnitSuite) TestPolicy_waitsUntilNetworkReturns() {
	t := suite.T()
	ctx, flush := tester.NewContext(t)
	defer flush()

	calls := 0
	err := fastPolicy(time.Minute).do(ctx, func() error {
		calls++
		if calls <= 25 {
			return noRoute()
		}

		return nil
	})

	require.NoError(t, err, "the request succeeds once the network is back")
	assert.Equal(t, 26, calls, "25 failed attempts during the outage, then one that worked")
}

func (suite *NetworkOutageUnitSuite) TestPolicy_givesUpAfterMax() {
	t := suite.T()
	ctx, flush := tester.NewContext(t)
	defer flush()

	start := time.Now()
	err := fastPolicy(50*time.Millisecond).do(ctx, func() error { return noRoute() })

	require.Error(t, err)
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond, "waited the full outage window")
	assert.True(t, IsErrNetworkOutageExceeded(err))
	assert.False(t, IsErrTransientNetwork(err), "no other layer may start another wait")
	assert.ErrorIs(t, err, syscall.EHOSTUNREACH, "the original cause is kept")
	assert.Contains(t, err.Error(), "gave up")
}

func (suite *NetworkOutageUnitSuite) TestPolicy_otherErrorsAreNotRetried() {
	t := suite.T()
	ctx, flush := tester.NewContext(t)
	defer flush()

	calls := 0
	err := fastPolicy(time.Minute).do(ctx, func() error {
		calls++
		return assert.AnError
	})

	assert.ErrorIs(t, err, assert.AnError)
	assert.Equal(t, 1, calls)
}

func (suite *NetworkOutageUnitSuite) TestPolicy_disabled() {
	t := suite.T()
	ctx, flush := tester.NewContext(t)
	defer flush()

	calls := 0
	err := fastPolicy(0).do(ctx, func() error {
		calls++
		return noRoute()
	})

	assert.ErrorIs(t, err, syscall.EHOSTUNREACH)
	assert.False(t, IsErrNetworkOutageExceeded(err))
	assert.Equal(t, 1, calls)
}

func (suite *NetworkOutageUnitSuite) TestPolicy_stopsWhenContextEnds() {
	t := suite.T()
	ctx, flush := tester.NewContext(t)
	defer flush()

	ctx, cancel := context.WithCancel(ctx)
	calls := 0
	err := fastPolicy(time.Hour).do(ctx, func() error {
		calls++
		if calls == 3 {
			cancel()
		}

		return noRoute()
	})

	assert.ErrorIs(t, err, context.Canceled)
	assert.LessOrEqual(t, calls, 4)
}

func (suite *NetworkOutageUnitSuite) TestAdapterPolicy_matchesTextOnlyErrors() {
	p := adapterOutagePolicy(time.Hour)
	t := suite.T()

	assert.True(t, p.isDown(assert.AnError) == false)
	// how the identity library reports an unreachable token endpoint.
	assert.True(t, p.isDown(&textErr{"ClientSecretCredential: dial tcp 20.190.160.30:443: connect: no route to host"}))
	assert.True(t, p.isDown(&textErr{"lookup login.microsoftonline.com: no such host"}))
	assert.False(t, p.isDown(&networkOutageError{err: noRoute()}))
}

type textErr struct{ s string }

func (e *textErr) Error() string { return e.s }

// pipeline that hands the request to a function, standing in for the rest
// of the middleware chain and the network.
type funcPipeline struct {
	next func(*http.Request) (*http.Response, error)
}

func (p funcPipeline) Next(req *http.Request, _ int) (*http.Response, error) {
	return p.next(req)
}

func (p funcPipeline) GetMiddlewareCount() int { return 1 }

var _ khttp.Pipeline = funcPipeline{}

func (suite *NetworkOutageUnitSuite) TestMiddleware() {
	table := []struct {
		name       string
		method     string
		body       func() io.Reader
		failures   int
		expectErr  bool
		expectSent int
	}{
		{name: "GET survives an outage", method: http.MethodGet, failures: 10, expectSent: 11},
		{name: "GET without outage", method: http.MethodGet, failures: 0, expectSent: 1},
		{
			name:     "PUT body is sent again in full",
			method:   http.MethodPut,
			body:     func() io.Reader { return strings.NewReader("chunk") },
			failures: 3, expectSent: 4,
		},
		{
			// a POST may already have been carried out: never send it twice.
			name:     "POST is not resent",
			method:   http.MethodPost,
			body:     func() io.Reader { return strings.NewReader("new item") },
			failures: 3, expectErr: true, expectSent: 1,
		},
	}

	for _, test := range table {
		suite.Run(test.name, func() {
			t := suite.T()
			ctx, flush := tester.NewContext(t)
			defer flush()

			var body io.Reader
			if test.body != nil {
				body = test.body()
			}

			req, err := http.NewRequestWithContext(ctx, test.method, "https://graph.microsoft.com/v1.0/x", body)
			require.NoError(t, err)

			sent := 0
			pipe := funcPipeline{next: func(r *http.Request) (*http.Response, error) {
				sent++

				if r.Body != nil {
					b, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					assert.Equal(t, test.body == nil, len(b) == 0)

					if test.body != nil {
						want, _ := io.ReadAll(test.body())
						assert.Equal(t, string(want), string(b), "full body on every attempt")
					}
				}

				if sent <= test.failures {
					return nil, noRoute()
				}

				return &http.Response{StatusCode: http.StatusOK}, nil
			}}

			mw := &networkOutageMiddleware{policy: fastPolicy(time.Minute)}
			resp, err := mw.Intercept(pipe, 0, req)

			assert.Equal(t, test.expectSent, sent)

			if test.expectErr {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})
	}
}

// failingTransport fails the first n requests the way a dropped route does,
// then lets requests through to the real server.
type failingTransport struct {
	failures int32
	n        atomic.Int32
	next     http.RoundTripper
}

func (ft *failingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if ft.n.Add(1) <= ft.failures {
		return nil, &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.EHOSTUNREACH)}
	}

	return ft.next.RoundTrip(req)
}

// The full chain an item download goes through: the item arrives even
// though the network was gone for longer than the normal retries last.
func (suite *NetworkOutageUnitSuite) TestHTTPWrapper_itemSurvivesOutage() {
	t := suite.T()
	ctx, flush := tester.NewContext(t)
	defer flush()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("mail body"))
	}))
	defer srv.Close()

	// more failures than RetryMiddleware (3) and the connection retries
	// together would absorb.
	ft := &failingTransport{failures: 20, next: http.DefaultTransport}

	cc := populateConfig(MinimumBackoff(100 * time.Millisecond))
	mws := internalMiddleware(cc, nil)

	for _, mw := range mws {
		if om, ok := mw.(*networkOutageMiddleware); ok {
			om.policy.firstWait = time.Millisecond
			om.policy.maxWait = 5 * time.Millisecond
		}
	}

	client := &http.Client{Transport: khttp.NewCustomTransportWithParentTransport(ft, mws...)}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "mail body", string(b))
	assert.Greater(t, ft.n.Load(), int32(20))
}

func (suite *NetworkOutageUnitSuite) TestMiddleware_reconnectsBeforeEachRetry() {
	t := suite.T()
	ctx, flush := tester.NewContext(t)
	defer flush()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://graph.microsoft.com/v1.0/x", nil)
	require.NoError(t, err)

	var (
		sent        int
		reconnects  int
		reconnectAt []int
	)

	pipe := funcPipeline{next: func(*http.Request) (*http.Response, error) {
		sent++
		if sent <= 3 {
			return nil, noRoute()
		}

		return &http.Response{StatusCode: http.StatusOK}, nil
	}}

	mw := &networkOutageMiddleware{
		policy: fastPolicy(time.Minute),
		reconnect: func() {
			reconnects++
			reconnectAt = append(reconnectAt, sent)
		},
	}

	_, err = mw.Intercept(pipe, 0, req)
	require.NoError(t, err)

	assert.Equal(t, 3, reconnects, "a fresh connection for every attempt after a failure")
	assert.Equal(t, []int{1, 2, 3}, reconnectAt, "never before the first attempt")
}

func (suite *NetworkOutageUnitSuite) TestTransport_detectsDeadConnections() {
	t := suite.T()

	tr := newResilientTransport()

	require.NotNil(t, tr.HTTP2, "HTTP/2 pings must be on")
	assert.Equal(t, http2PingAfterSilence, tr.HTTP2.SendPingTimeout)
	assert.Equal(t, http2PingTimeout, tr.HTTP2.PingTimeout)
	assert.Equal(t, responseHeaderTimeout, tr.ResponseHeaderTimeout)
	assert.True(t, tr.ForceAttemptHTTP2)
	assert.NotNil(t, tr.DialContext)
}

// After an outage the next request must not reuse the connection that was
// open before it: the server sees a new connection.
func (suite *NetworkOutageUnitSuite) TestReconnect_newConnectionAfterFailure() {
	t := suite.T()
	ctx, flush := tester.NewContext(t)
	defer flush()

	var conns atomic.Int32

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()

	defer srv.Close()

	cc := populateConfig()
	client := &http.Client{Transport: cc.transport()}

	get := func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		require.NoError(t, err)

		resp, err := client.Do(req)
		require.NoError(t, err)

		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	get()
	get()
	assert.Equal(t, int32(1), conns.Load(), "connections are reused normally")

	cc.reconnect()
	get()
	assert.Equal(t, int32(2), conns.Load(), "after reconnect a new connection is made")
}

// Graph clients send their traffic over the resilient transport.
func (suite *NetworkOutageUnitSuite) TestKiotaClientUsesResilientTransport() {
	t := suite.T()

	hc, cc := KiotaHTTPClient(nil)
	require.NotNil(t, hc.Transport)

	tr := cc.transport()
	assert.NotNil(t, tr.HTTP2, "the client's transport has pings on")
	assert.Same(t, tr, cc.transport(), "one transport per client, so reconnect drops its connections")
}

// A dead HTTP/2 session fails every request on it with a plain-text error;
// those requests must wait and be sent again, not be lost.
func (suite *NetworkOutageUnitSuite) TestMiddleware_deadHTTP2SessionIsRetried() {
	t := suite.T()
	ctx, flush := tester.NewContext(t)
	defer flush()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://graph.microsoft.com/v1.0/x", nil)
	require.NoError(t, err)

	sent := 0
	pipe := funcPipeline{next: func(*http.Request) (*http.Response, error) {
		sent++
		if sent == 1 {
			return nil, &url.Error{Op: "Get", URL: "https://graph.microsoft.com/v1.0/x", Err: &textErr{"http2: client connection lost"}}
		}

		return &http.Response{StatusCode: http.StatusOK}, nil
	}}

	mw := &networkOutageMiddleware{policy: fastPolicy(time.Minute), reconnect: func() {}}
	resp, err := mw.Intercept(pipe, 0, req)

	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 2, sent)
}
