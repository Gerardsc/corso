package graph

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/alcionai/clues"
	khttp "github.com/microsoft/kiota-http-go"

	"github.com/Gerardsc/corso/src/pkg/filters"
	"github.com/Gerardsc/corso/src/pkg/logger"
)

// A backup can run for many hours. Somewhere between corso and Microsoft a
// router may fail over, a DSL line may reconnect, or a NAT gateway may
// restart. Each of those makes every request in flight fail at the same
// moment with "no route to host" or "connection reset". Retrying three times
// in twenty seconds is not enough to survive that: one such outage cost a
// single mailbox 554 items.
//
// Corso therefore waits the outage out. A request that fails because the
// network is unusable is sent again, with a growing pause between attempts,
// until it gets an answer or the network has been unusable for longer than
// maxNetworkOutage. Only then does the item fail.
const (
	defaultMaxNetworkOutage = 1 * time.Hour
	outageFirstWait         = 2 * time.Second
	outageLongestWait       = 1 * time.Minute
)

// networkOutageError is returned once corso stopped waiting for the network.
// It still wraps the original socket error, but it is no longer reported as
// transient: every retry layer above has to give up too, instead of starting
// another wait of its own.
type networkOutageError struct {
	err    error
	waited time.Duration
}

func (e *networkOutageError) Error() string {
	return fmt.Sprintf(
		"network unusable for %s, gave up: %v",
		e.waited.Round(time.Second),
		e.err)
}

func (e *networkOutageError) Unwrap() error { return e.err }

// IsErrNetworkOutageExceeded reports whether err is the result of corso
// giving up after the network stayed unusable for too long.
func IsErrNetworkOutageExceeded(err error) bool {
	var oe *networkOutageError
	return errors.As(err, &oe)
}

// outagePolicy decides how long to keep trying while the network is down.
type outagePolicy struct {
	// max is how long the network may stay unusable before giving up.
	// Zero or less disables waiting.
	max       time.Duration
	firstWait time.Duration
	maxWait   time.Duration
	// isDown reports whether err means the network is unusable.
	isDown func(error) bool
}

func newOutagePolicy(max time.Duration) outagePolicy {
	return outagePolicy{
		max:       max,
		firstWait: outageFirstWait,
		maxWait:   outageLongestWait,
		isDown:    IsErrTransientNetwork,
	}
}

// do calls try until it succeeds, fails for a reason other than the network,
// ctx ends, or the network has been unusable for longer than p.max.
func (p outagePolicy) do(ctx context.Context, try func() error) error {
	var (
		down time.Time
		wait = p.firstWait
	)

	for {
		err := try()

		if err == nil {
			if !down.IsZero() {
				logger.Ctx(ctx).Infow(
					"network usable again, continuing",
					"outage", time.Since(down).Round(time.Second).String())
			}

			return nil
		}

		if p.max <= 0 || IsErrNetworkOutageExceeded(err) || !p.isDown(err) {
			return err
		}

		if down.IsZero() {
			down = time.Now()

			logger.CtxErr(ctx, err).Infow(
				"network unusable, waiting for it to come back",
				"max_wait", p.max.String())
		}

		waited := time.Since(down)
		if waited >= p.max {
			return &networkOutageError{err: err, waited: waited}
		}

		pause := min(wait, p.max-waited)
		timer := time.NewTimer(pause)

		select {
		case <-ctx.Done():
			timer.Stop()
			return clues.StackWC(ctx, err, ctx.Err())
		case <-timer.C:
		}

		wait = min(wait*2, p.maxWait)
	}
}

// networkDownMsgs match network errors that carry no error type, or whose
// type was lost on the way up, for example when the token endpoint could not
// be reached and the identity library reported it as text.
var networkDownMsgs = filters.In([]string{
	"no route to host",
	"network is unreachable",
	"connection reset by peer",
	"no such host",
	"i/o timeout",
	// an HTTP/2 ping found the session dead: every request on it fails
	// with this, and must be sent again over a new connection.
	"http2: client connection lost",
	"client connection force closed",
	"use of closed network connection",
	"TLS handshake timeout",
	"server sent GOAWAY",
	"unexpected EOF",
})

// adapterOutagePolicy is used around a whole graph call, where errors may
// only carry the socket error as text.
func adapterOutagePolicy(max time.Duration) outagePolicy {
	p := newOutagePolicy(max)
	p.isDown = func(err error) bool {
		if IsErrNetworkOutageExceeded(err) {
			return false
		}

		return IsErrTransientNetwork(err) || networkDownMsgs.Compare(err.Error())
	}

	return p
}

// networkOutageMiddleware resends a request while the network is unusable.
// It sits outside the concurrency limiter, so requests that are waiting for
// the network do not hold on to one of a mailbox's four request slots.
type networkOutageMiddleware struct {
	policy outagePolicy
	// reconnect, when set, is called before each new attempt so that it is
	// not sent over a connection the outage broke.
	reconnect func()
}

func (mw *networkOutageMiddleware) Intercept(
	pipeline khttp.Pipeline,
	middlewareIndex int,
	req *http.Request,
) (*http.Response, error) {
	if !canResend(req) {
		return pipeline.Next(req, middlewareIndex)
	}

	var (
		resp  *http.Response
		first = true
	)

	err := mw.policy.do(getReqCtx(req), func() error {
		if !first {
			if mw.reconnect != nil {
				mw.reconnect()
			}

			if err := rewindBody(req); err != nil {
				// not a network error, so the policy stops here.
				return err
			}
		}

		first = false

		var err error

		resp, err = pipeline.Next(req, middlewareIndex)

		return err
	})

	return resp, err
}

// canResend reports whether sending req a second time is harmless: the
// method is idempotent and the body, if any, can be read again.
func canResend(req *http.Request) bool {
	if req == nil {
		return false
	}

	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions,
		http.MethodPut, http.MethodDelete:
	default:
		return false
	}

	if req.Body == nil || req.Body == http.NoBody || req.GetBody != nil {
		return true
	}

	_, ok := req.Body.(io.Seeker)

	return ok
}

func rewindBody(req *http.Request) error {
	if req.Body == nil || req.Body == http.NoBody {
		return nil
	}

	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return clues.Wrap(err, "rewinding request body")
		}

		req.Body = body

		return nil
	}

	if s, ok := req.Body.(io.Seeker); ok {
		_, err := s.Seek(0, io.SeekStart)
		return clues.Wrap(err, "rewinding request body").OrNil()
	}

	return clues.New("request body cannot be rewound")
}

// Connections that died during an outage must not be used again: a request
// sent over a TCP or HTTP/2 session whose other end is gone waits until the
// client timeout (an hour) before it fails. Three things prevent that:
//
//   - TCP keepalive probes and HTTP/2 pings notice a silent, dead session
//     within about a minute and close it;
//   - a response must start within responseHeaderTimeout;
//   - after every network failure, all idle connections are closed, so the
//     next attempt dials a fresh connection instead of reusing a broken one.
const (
	dialTimeout           = 30 * time.Second
	tcpKeepAliveIdle      = 30 * time.Second
	tcpKeepAliveInterval  = 10 * time.Second
	tcpKeepAliveCount     = 3
	http2PingAfterSilence = 30 * time.Second
	http2PingTimeout      = 15 * time.Second
	responseHeaderTimeout = 10 * time.Minute
)

// newResilientTransport returns the transport all graph traffic uses.
func newResilientTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ForceAttemptHTTP2 = true
	t.DisableCompression = false
	t.ResponseHeaderTimeout = responseHeaderTimeout

	dialer := &net.Dialer{
		Timeout: dialTimeout,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     tcpKeepAliveIdle,
			Interval: tcpKeepAliveInterval,
			Count:    tcpKeepAliveCount,
		},
	}
	t.DialContext = dialer.DialContext

	t.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: http2PingAfterSilence,
		PingTimeout:     http2PingTimeout,
	}

	return t
}

// transport returns the client's transport, building it on first use.
func (c *clientConfig) transport() *http.Transport {
	c.transportOnce.Do(func() {
		c.httpTransport = newResilientTransport()
	})

	return c.httpTransport
}

// reconnect drops the connections that are not in use, so the next request
// sets up a new one.
func (c *clientConfig) reconnect() {
	c.transport().CloseIdleConnections()
}
