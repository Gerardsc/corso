package graph

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
	"unsafe"

	"github.com/Gerardsc/corso/src/internal/common/crash"
	"github.com/Gerardsc/corso/src/internal/common/idname"
	"github.com/Gerardsc/corso/src/internal/events"
	"github.com/Gerardsc/corso/src/pkg/count"
	"github.com/Gerardsc/corso/src/pkg/dttm"
	"github.com/Gerardsc/corso/src/pkg/errs/core"
	"github.com/Gerardsc/corso/src/pkg/filters"
	"github.com/Gerardsc/corso/src/pkg/logger"
	"github.com/Gerardsc/corso/src/pkg/path"
	"github.com/alcionai/clues"
	abstractions "github.com/microsoft/kiota-abstractions-go"
	"github.com/microsoft/kiota-abstractions-go/serialization"
	khttp "github.com/microsoft/kiota-http-go"
	msgraphsdkgo "github.com/microsoftgraph/msgraph-sdk-go"
	msgraphgocore "github.com/microsoftgraph/msgraph-sdk-go-core"
	"github.com/pkg/errors"
)

const (
	locationHeader      = "Location"
	rateLimitHeader     = "RateLimit-Limit"
	rateRemainingHeader = "RateLimit-Remaining"
	rateResetHeader     = "RateLimit-Reset"
	retryAfterHeader    = "Retry-After"
	retryAttemptHeader  = "Retry-Attempt"
)

type QueryParams struct {
	Category          path.CategoryType
	ProtectedResource idname.Provider
	TenantID          string
}

// ---------------------------------------------------------------------------
// Interfaces
// ---------------------------------------------------------------------------

type Servicer interface {
	// Client() returns msgraph Service client that can be used to process and execute
	// the majority of the queries to the M365 Backstore
	Client() *msgraphsdkgo.GraphServiceClient
	// Adapter() returns GraphRequest adapter used to process large requests, create batches
	// and page iterators
	Adapter() abstractions.RequestAdapter
}

// ---------------------------------------------------------------------------
// Service Handler
// ---------------------------------------------------------------------------

var _ Servicer = &Service{}

type Service struct {
	adapter abstractions.RequestAdapter
	client  *msgraphsdkgo.GraphServiceClient
}

func NewService(adapter abstractions.RequestAdapter) *Service {
	return &Service{
		adapter: adapter,
		client:  msgraphsdkgo.NewGraphServiceClient(adapter),
	}
}

func (s Service) Adapter() abstractions.RequestAdapter {
	return s.adapter
}

func (s Service) Client() *msgraphsdkgo.GraphServiceClient {
	return s.client
}

// Seraialize writes an M365 parsable object into a byte array using the built-in
// application/json writer within the adapter.
func (s Service) Serialize(object serialization.Parsable) ([]byte, error) {
	writer, err := s.adapter.GetSerializationWriterFactory().GetSerializationWriter("application/json")
	if err != nil || writer == nil {
		return nil, clues.Wrap(err, "creating json serialization writer")
	}

	err = writer.WriteObjectValue("", object)
	if err != nil {
		return nil, clues.Wrap(err, "serializing object")
	}

	return writer.GetSerializedContent()
}

// ---------------------------------------------------------------------------
// Adapter
// ---------------------------------------------------------------------------

// CreateAdapter uses provided credentials to log into M365 using Kiota Azure Library
// with Azure identity package. An adapter object is a necessary to component
// to create a graph api client connection.
func CreateAdapter(
	tenant, client, secret string,
	counter *count.Bus,
	opts ...Option,
) (abstractions.RequestAdapter, error) {
	auth, err := GetAuth(tenant, client, secret)
	if err != nil {
		return nil, err
	}

	httpClient, cc := KiotaHTTPClient(counter, opts...)

	adpt, err := msgraphsdkgo.NewGraphRequestAdapterWithParseNodeFactoryAndSerializationWriterFactoryAndHttpClient(
		auth,
		nil, nil,
		httpClient)
	if err != nil {
		return nil, clues.Stack(err)
	}

	return wrapAdapter(adpt, cc), nil
}

// KiotaHTTPClient creates a httpClient with middlewares and timeout configured
// for use in the graph adapter.
//
// Re-use of http clients is critical, or else we leak OS resources
// and consume relatively unbound socket connections.  It is important
// to centralize this client to be passed downstream where api calls
// can utilize it on a per-download basis.
func KiotaHTTPClient(
	counter *count.Bus,
	opts ...Option,
) (*http.Client, *clientConfig) {
	var (
		clientOptions = msgraphsdkgo.GetDefaultClientOptions()
		cc            = populateConfig(opts...)
		middlewares   = kiotaMiddlewares(&clientOptions, cc, counter)
		httpClient    = msgraphgocore.GetDefaultClient(&clientOptions, middlewares...)
	)

	httpClient.Transport = khttp.NewCustomTransportWithParentTransport(cc.transport(), middlewares...)
	cc.apply(httpClient)

	return httpClient, cc
}

// ---------------------------------------------------------------------------
// HTTP Client Config
// ---------------------------------------------------------------------------

const (
	defaultDelay             = 3 * time.Second
	defaultHTTPClientTimeout = 1 * time.Hour

	// Default retry count for retry middlewares
	defaultMaxRetries = 3
	// Retry count for graph adapter
	//
	// Bumping retries to 6 since we have noticed that auth token expiry errors
	// may continue to persist even after 3 retries.
	adapterMaxRetries = 6

	// FIXME: This should ideally be 0, but if we set to 0, graph
	// client with automatically set the context timeout to 0 as
	// well which will make the client unusable.
	// https://github.com/microsoft/kiota-http-go/pull/71
	defaultNoTimeout = 48 * time.Hour
)

type clientConfig struct {
	timeout time.Duration
	// MaxConnectionRetries is the number of connection-level retries that
	// attempt to re-run the request due to a broken or closed connection.
	maxConnectionRetries int
	// MaxRetries is the number of middleware retires attempted
	// before returning with failure
	maxRetries int
	// The minimum delay in seconds between retries
	minDelay time.Duration
	// requesterAuth sets the authorization step for requester-compliant clients.
	// if non-nil, it will ensure calls are authorized before querying.
	// does not get consumed by the standard graph client, which already comes
	// packaged with an auth protocol.
	requesterAuth authorizer
	// concurrencyLimit is the number of Graph requests this client may have in
	// flight at the same time.  Always a value clampConcurrencyLimit returned,
	// so it is always between 1 and maxConcurrentRequests inclusive and is
	// never zero, even for a clientConfig nobody passed options to.
	concurrencyLimit int
	// installedConcurrencyLimiter is the limiter kiotaMiddlewares actually
	// built for this client, recorded so ConcurrencyLimit() can report the
	// capacity of the semaphore requests really pass through rather than the
	// capacity that was asked for.  Those two can only differ if something
	// goes wrong, which is exactly why the reported value is taken from the
	// installed limiter: a test that reads the requested value cannot tell
	// whether the request was honoured.
	installedConcurrencyLimiter *concurrencyLimiterMiddleware
	// installedHTTPClient is the http.Client this config was applied to,
	// recorded by apply so HTTPClientTimeout() can report the timeout the
	// client's requests are actually subject to, read from the client itself
	// rather than from the timeout field above.  Same reasoning as
	// installedConcurrencyLimiter: a guard that reads the requested value
	// restates the configuration instead of checking it was honoured.
	installedHTTPClient *http.Client

	// sharedThrottle, when set, supplies the concurrency limiter and the
	// Retry-After fence instead of building ones private to this client.
	sharedThrottle *SharedThrottle

	// maxNetworkOutage is how long a request keeps waiting for the network
	// to come back before the item it belongs to fails.
	maxNetworkOutage time.Duration

	// httpTransport is the transport this client's requests go out over,
	// see transport().
	transportOnce sync.Once
	httpTransport *http.Transport

	appendMiddleware []khttp.Middleware
}

type Option func(*clientConfig)

// populate constructs a clientConfig according to the provided options.
func populateConfig(opts ...Option) *clientConfig {
	cc := clientConfig{
		maxConnectionRetries: adapterMaxRetries,
		maxRetries:           defaultMaxRetries,
		minDelay:             defaultDelay,
		timeout:              defaultHTTPClientTimeout,
		concurrencyLimit:     maxConcurrentRequests,
		maxNetworkOutage:     defaultMaxNetworkOutage,
	}

	for _, opt := range opts {
		opt(&cc)
	}

	return &cc
}

// apply updates the http.Client with the expected options, and records the
// client so the adapter built on it can report what was actually applied.
func (c *clientConfig) apply(hc *http.Client) {
	hc.Timeout = c.timeout
	c.installedHTTPClient = hc
}

// NoTimeout sets the httpClient.Timeout to 48 hours (eg: unlimited).
// The resulting client isn't suitable for most queries, due to the
// capacity for a call to persist forever.  This configuration should
// only be used when downloading very large files.
func NoTimeout() Option {
	return func(c *clientConfig) {
		c.timeout = defaultNoTimeout
	}
}

func Timeout(timeout time.Duration) Option {
	return func(c *clientConfig) {
		c.timeout = timeout
	}
}

// ConcurrencyLimit sets how many Graph requests the client being built may
// have in flight at the same time.  The capacity belongs to that one client:
// two clients built with different limits do not share a semaphore, and a
// client built later in the process is never constrained by one built earlier.
//
// Values outside 1..maxConcurrentRequests, including the zero value, become
// maxConcurrentRequests - see clampConcurrencyLimit.  A client built with no
// options at all gets maxConcurrentRequests, so there is no way to construct a
// Graph client with no concurrency limiter.
//
// api.NewClient sets this from its caller's
// control.Options.Parallelism.ItemFetch, which is where the value k3ep or the
// CLI chose actually enters.  Because options are applied in order, an opts
// slice may override it afterwards.
func ConcurrencyLimit(capacity int) Option {
	return func(c *clientConfig) {
		c.concurrencyLimit = clampConcurrencyLimit(capacity)
	}
}

// ShareThrottle makes the client being built use the concurrency limiter and
// Retry-After fence held by st, instead of its own.  Clients that reach the
// same mailbox (api.Client's Stable, LargeItem and paged services) must share
// one, or their limits add up.  See SharedThrottle.
func ShareThrottle(st *SharedThrottle) Option {
	return func(c *clientConfig) {
		c.sharedThrottle = st
	}
}

func MaxRetries(max int) Option {
	return func(c *clientConfig) {
		if max < 0 {
			max = 0
		} else if max > 5 {
			max = 5
		}

		c.maxRetries = max
	}
}

func MinimumBackoff(min time.Duration) Option {
	return func(c *clientConfig) {
		if min < 100*time.Millisecond {
			min = 100 * time.Millisecond
		} else if min > 5*time.Second {
			min = 5 * time.Second
		}

		c.minDelay = min
	}
}

// MaxNetworkOutage sets how long requests keep waiting for the network to
// come back after it became unusable.  Zero disables waiting.
func MaxNetworkOutage(d time.Duration) Option {
	return func(c *clientConfig) {
		if d < 0 {
			d = 0
		}

		c.maxNetworkOutage = d
	}
}

func appendMiddleware(mw ...khttp.Middleware) Option {
	return func(c *clientConfig) {
		if len(mw) > 0 {
			c.appendMiddleware = mw
		}
	}
}

func MaxConnectionRetries(max int) Option {
	return func(c *clientConfig) {
		if max < 0 {
			max = 0
		} else if max > 5 {
			max = 5
		}

		c.maxConnectionRetries = max
	}
}

func AuthorizeRequester(a authorizer) Option {
	return func(c *clientConfig) {
		c.requesterAuth = a
	}
}

// ---------------------------------------------------------------------------
// Middleware Control
// ---------------------------------------------------------------------------

// kiotaMiddlewares creates a default slice of middleware for the Graph Client.
func kiotaMiddlewares(
	options *msgraphgocore.GraphClientOptions,
	cc *clientConfig,
	counter *count.Bus,
) []khttp.Middleware {
	retryOptions := khttp.RetryHandlerOptions{
		ShouldRetry: func(
			delay time.Duration,
			executionCount int,
			request *http.Request,
			response *http.Response,
		) bool {
			return true
		},
		MaxRetries:   cc.maxRetries,
		DelaySeconds: int(cc.minDelay.Seconds()),
	}

	mw := []khttp.Middleware{
		msgraphgocore.NewGraphTelemetryHandler(options),
		&networkOutageMiddleware{
			policy:    newOutagePolicy(cc.maxNetworkOutage),
			reconnect: cc.reconnect,
		},
		&RetryMiddleware{
			MaxRetries: cc.maxRetries,
			Delay:      cc.minDelay,
		},
		// We use default kiota retry handler for 503 and 504 errors
		khttp.NewRetryHandlerWithOptions(retryOptions),
		khttp.NewRedirectHandler(),
		khttp.NewCompressionHandler(),
		khttp.NewParametersNameDecodingHandler(),
		khttp.NewUserAgentHandler(),
		&LoggingMiddleware{},
	}

	// Every client gets a concurrency limiter.  This is unconditional on
	// purpose: there is no way to build a Graph client here without one.
	// populateConfig defaults concurrencyLimit to maxConcurrentRequests, so
	// even a zero-value clientConfig produces a usable semaphore.  Clients
	// built with ShareThrottle use the shared limiter and fence, so that
	// clients reaching the same mailbox stay within its limit together;
	// all others get ones private to them.
	var (
		limiter *concurrencyLimiterMiddleware
		fence   *timedFence
	)

	if cc.sharedThrottle != nil {
		limiter, fence = cc.sharedThrottle.parts(cc.concurrencyLimit)
	} else {
		limiter = generateConcurrencyLimiter(cc.concurrencyLimit)
		fence = newTimedFence()
	}

	cc.installedConcurrencyLimiter = limiter
	mw = append(mw, limiter)

	throttler := &throttlingMiddleware{
		tf:      fence,
		counter: counter,
	}

	mw = append(
		mw,
		throttler,
		&RateLimiterMiddleware{},
		&MetricsMiddleware{
			counter: counter,
		})

	if len(cc.appendMiddleware) > 0 {
		mw = append(mw, cc.appendMiddleware...)
	}

	return mw
}

// ---------------------------------------------------------------------------
// Graph Api Adapter Wrapper
// ---------------------------------------------------------------------------

var _ abstractions.RequestAdapter = &adapterWrap{}

const (
	// Delay between retry attempts
	adapterRetryDelay = 3 * time.Second
)

// adapterWrap takes a GraphRequestAdapter and replaces the Send() function to
// act as a middleware for all http calls.  Certain error conditions never reach
// the the client middleware layer, and therefore miss out on logging and retries.
// By hijacking the Send() call, we can ensure three basic needs:
// 1. Panics generated by the graph client are caught instead of crashing corso.
// 2. Http and Http2 connection closures are retried.
// 3. Error and debug conditions are logged.
type adapterWrap struct {
	abstractions.RequestAdapter
	config     *clientConfig
	retryDelay time.Duration
}

func wrapAdapter(gra *msgraphsdkgo.GraphRequestAdapter, cc *clientConfig) *adapterWrap {
	return &adapterWrap{
		RequestAdapter: gra,
		config:         cc,
		retryDelay:     adapterRetryDelay,
	}
}

// ConcurrencyLimit reports the number of Graph requests this adapter's client
// may have in flight at the same time, read from the capacity of the
// semaphore in the concurrency limiter kiotaMiddlewares installed for this
// client and no other.  It is the installed capacity, not the requested one,
// so a caller cannot be told the limit it asked for while requests pass
// through a different - or shared, or absent - semaphore.  A client with no
// limiter installed reports 0, which no clamped capacity ever is.
//
// adapterWrap is unexported, so this is only reachable by asserting the
// abstractions.RequestAdapter returned by CreateAdapter (or held by a
// graph.Service, or by api.Client.Stable/LargeItem) against a one-method
// interface.  It exists so a caller - in practice a test - can confirm which
// capacity a particular client was built with, which is the whole point of
// the capacity being per client; nothing in this fork's non-test code reads
// it.
// ThrottleIdentity reports the address of the concurrency limiter this
// adapter's requests pass through, so a test can tell whether two adapters
// share one.  Nothing in non-test code reads it.
func (aw *adapterWrap) ThrottleIdentity() uintptr {
	if aw.config == nil || aw.config.installedConcurrencyLimiter == nil {
		return 0
	}

	return uintptr(unsafe.Pointer(aw.config.installedConcurrencyLimiter))
}

func (aw *adapterWrap) ConcurrencyLimit() int {
	if aw.config == nil || aw.config.installedConcurrencyLimiter == nil {
		return 0
	}

	return cap(aw.config.installedConcurrencyLimiter.semaphore)
}

// HTTPClientTimeout reports the Timeout of the http.Client this adapter sends
// its requests through, read from that client rather than from the timeout
// the caller requested.  A client never applied reports 0.
//
// Like ConcurrencyLimit, adapterWrap is unexported, so this is reachable only
// by structural assertion, and nothing in this fork's non-test code reads it.
// It exists so api's tests can guard a call-site property that no test in
// this package can see: that api.newLargeItemService's client really keeps
// NoTimeout even when api.NewClient's caller passes graph.Timeout.
func (aw *adapterWrap) HTTPClientTimeout() time.Duration {
	if aw.config == nil || aw.config.installedHTTPClient == nil {
		return 0
	}

	return aw.config.installedHTTPClient.Timeout
}

// Graph may abruptly close connections, which we should retry.
var connectionEnded = filters.In([]string{
	"connection reset by peer",
	"client connection force closed",
	"read: connection timed out",
	"no route to host",
	"network is unreachable",
})

func (aw *adapterWrap) Send(
	ctx context.Context,
	requestInfo *abstractions.RequestInformation,
	constructor serialization.ParsableFactory,
	errorMappings abstractions.ErrorMappings,
) (sp serialization.Parsable, e error) {
	defer func() {
		if crErr := crash.Recovery(ctx, recover(), "graph adapter request"); crErr != nil {
			e = Stack(ctx, crErr)
		}
	}()

	retriedErrors := []string{}

	// This external retry wrapper is unsophisticated, but should
	// only retry under certain circumstances
	// 1. stream errors from http/2, which will fail before we reach
	// client middleware handling.
	// 2. jwt token invalidation, which requires a re-auth that's handled
	// in the Send() call, before reaching client middleware.
	for i := 0; i < aw.config.maxConnectionRetries+1; i++ {
		if i > 0 {
			time.Sleep(aw.retryDelay)
		}

		ictx := clues.Add(
			ctx,
			"request_retry_iter", i,
			"request_start_time", dttm.Now())

		var resp serialization.Parsable

		sendOnce := func() error {
			var err error

			resp, err = aw.RequestAdapter.Send(ictx, requestInfo, constructor, errorMappings)

			return err
		}

		var err error

		// Fetching a token happens here, before the request reaches the
		// middleware, so an outage at that moment has to be waited out here.
		if requestInfo.Method.String() == http.MethodGet {
			err = adapterOutagePolicy(aw.config.maxNetworkOutage).do(ictx, sendOnce)
		} else {
			err = sendOnce()
		}

		if err == nil {
			return resp, nil
		}

		err = stackWithCoreErr(ictx, err, 1)
		e = err

		if IsErrNetworkOutageExceeded(err) {
			// the middleware already waited for the network as long as allowed.
			break
		}

		if IsErrTransientNetwork(err) ||
			connectionEnded.Compare(err.Error()) ||
			errors.Is(err, io.ErrUnexpectedEOF) {
			logger.Ctx(ictx).Debug("http connection error")
			events.Inc(events.APICall, "connectionerror")
		} else if errors.Is(err, core.ErrAuthTokenExpired) {
			logger.Ctx(ictx).Debug("bad jwt token")
			events.Inc(events.APICall, "badjwttoken")
		} else if requestInfo.Method.String() == http.MethodGet && IsErrInvalidRequest(err) {
			// Graph may sometimes return a transient 400 response during onedrive
			// and sharepoint backup. This is pending investigation on msft end, retry
			// for now as it's a transient issue. Restrict retries to GET requests only
			// to limit the scope of this fix.
			logger.Ctx(ictx).Debug("invalid request")
			events.Inc(events.APICall, "invalidgetrequest")
		} else if requestInfo.Method.String() == http.MethodGet && errors.Is(err, ErrNotFoundEmptyResp) {
			// We've started seeing 404s with no content being returned for messages
			// message attachments, and events. Attempting to manually fetch the items
			// succeeds. Therefore we want to retry these to see if we can work around
			// the problem.
			logger.Ctx(ictx).Debug("404 with no content")
			events.Inc(events.APICall, "notfoundnocontent")
		} else {
			// exit most errors without retry
			break
		}

		retriedErrors = append(retriedErrors, err.Error())
	}

	e = clues.Stack(e).
		With(
			"retried_errors", retriedErrors,
			"request_end_time", dttm.Now()).
		WithTrace(1).
		OrNil()

	// no chance of a non-error return here.
	// we handle that inside the loop.
	return nil, e
}
