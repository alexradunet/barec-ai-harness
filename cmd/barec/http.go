// HTTP over net/http: one blocking transfer at a time, which Ctrl-C, an idle limit or the caller can cut.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	netOK = iota
	netRefused
	netDNS
	netTimeout
	netConnect
	netCut
	netTLS
	netOther
	netCancelled
	netTooLarge
)

type httpResult struct {
	net         int // net*
	status      int
	body        []byte // the whole body unless onData took it
	contentType string
	retryAfter  string
	err         string // the transport's words for a failed transfer
	started     bool   // a final (not 1xx) status line arrived
}

type httpRequest struct {
	url          string
	headers      [][2]string
	body         *string // POST when set, else GET
	timeoutS     float64 // whole transfer; 0: none
	idleTimeoutS float64 // without a byte; 0: none
	cancellable  bool    // gCancel aborts it
	// Called with body bytes of a 2xx answer; false ends the transfer as netTooLarge.
	onData func(data []byte) bool
}

// One client for the process. Each transfer has a connection of its own: a model call takes seconds to minutes, so
// a kept connection saves nothing, and one the server closed meanwhile would be a failure of its own kind.
var httpClient = &http.Client{
	Transport: &http.Transport{
		Proxy:              http.ProxyFromEnvironment,
		ForceAttemptHTTP2:  true,
		DisableCompression: true, // the bytes are parsed as they come
		DisableKeepAlives:  true,
		DialContext:        (&net.Dialer{Timeout: 5 * time.Minute, KeepAlive: 30 * time.Second}).DialContext,
	},
	// A redirect would carry the configured headers (a key) to whatever address it names.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// transfer is what the watcher and the reader of one request share.
type transfer struct {
	lastData               atomic.Int64 // monotonic nanoseconds of the last byte
	idle, cancelled, total atomic.Bool
}

// watch cuts the transfer when the person stops the turn, when nothing has come for too long, or when its time is up.
func (t *transfer) watch(ctx context.Context, cancel context.CancelFunc, req *httpRequest, start time.Time) {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		now := time.Since(monoStart)
		switch {
		case req.cancellable && gCancel.Load():
			t.cancelled.Store(true)
		case req.idleTimeoutS > 0 && (now-time.Duration(t.lastData.Load())).Seconds() > req.idleTimeoutS:
			t.idle.Store(true)
		case req.timeoutS > 0 && time.Since(start).Seconds() > req.timeoutS:
			t.total.Store(true)
		default:
			continue
		}
		cancel()
		return
	}
}

// netKind is the kind of failure err is, for the words the person gets and for whether a retry can help.
func netKind(err error) int {
	var dns *net.DNSError
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var hostname x509.HostnameError
	var verify *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var op *net.OpError
	var timeout net.Error
	switch {
	case errors.As(err, &dns):
		return netDNS
	case errors.As(err, &unknown), errors.As(err, &invalid), errors.As(err, &hostname), errors.As(err, &verify):
		return netTLS
	case errors.Is(err, syscall.ECONNREFUSED):
		return netRefused
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.EPIPE), errors.As(err, &record):
		return netCut
	case errors.As(err, &timeout) && timeout.Timeout():
		return netTimeout
	case errors.As(err, &op) && op.Op == "dial":
		return netConnect
	}
	text := err.Error()
	if strings.Contains(text, "server closed") || strings.Contains(text, "http2:") ||
		strings.Contains(text, "stream error") || strings.Contains(text, "malformed HTTP response") ||
		strings.Contains(text, "connection reset") || strings.Contains(text, "broken pipe") {
		return netCut
	}
	return netOther
}

// errorWords is err without the address it happened at: an api_base may hold a user and a password.
func errorWords(err error) string {
	var at *url.Error
	if errors.As(err, &at) {
		err = at.Err
	}
	return err.Error()
}

func (t *transfer) fail(res *httpResult, err error, tooLarge bool) {
	switch {
	case t.cancelled.Load():
		res.net = netCancelled
	case tooLarge:
		res.net = netTooLarge
	case t.idle.Load() || t.total.Load():
		res.net = netTimeout
	default:
		res.net = netKind(err)
	}
	if tooLarge {
		res.err = fmt.Sprintf("the answer is larger than %d MiB, the most barec reads", maxAnswerBytes>>20)
	} else if t.idle.Load() || t.total.Load() {
		res.err = "the transfer timed out"
	} else {
		res.err = errorWords(err)
	}
}

func httpPerform(req *httpRequest) *httpResult {
	res := &httpResult{}
	httpPerformInto(req, res)
	return res
}

// httpPerformInto fills res as the answer comes, so that onData can read its status and content type.
func httpPerformInto(req *httpRequest, res *httpResult) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t := &transfer{}
	t.lastData.Store(int64(time.Since(monoStart)))
	method, body := "GET", io.Reader(nil)
	if req.body != nil {
		method, body = "POST", strings.NewReader(*req.body)
	}
	hr, err := http.NewRequestWithContext(ctx, method, req.url, body)
	if err != nil {
		res.net, res.err = netOther, errorWords(err)
		return
	}
	hr.Header.Set("User-Agent", "barec/"+barecVersion)
	hr.Header.Set("Accept", "*/*")
	for _, h := range req.headers {
		hr.Header.Set(h[0], h[1])
	}
	go t.watch(ctx, cancel, req, time.Now())
	resp, err := httpClient.Do(hr)
	if err != nil {
		t.fail(res, err, false)
		return
	}
	defer resp.Body.Close()
	res.started = true
	res.status = resp.StatusCode
	res.contentType = strStrip(resp.Header.Get("Content-Type"))
	res.retryAfter = strStrip(resp.Header.Get("Retry-After"))
	t.lastData.Store(int64(time.Since(monoStart)))
	buf := make([]byte, 65536)
	for {
		n, err := resp.Body.Read(buf)
		tooLarge := false
		if n > 0 {
			t.lastData.Store(int64(time.Since(monoStart)))
			switch {
			case req.onData != nil && res.status >= 200 && res.status < 300:
				tooLarge = !req.onData(buf[:n])
			case len(res.body)+n > maxAnswerBytes:
				tooLarge = true
			default:
				res.body = append(res.body, buf[:n]...)
			}
		}
		if tooLarge {
			t.fail(res, nil, true)
			return
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			t.fail(res, err, false)
			return
		}
	}
}

// httpGetJSON is the JSON a GET of url answers with; an error says, in words for the person, why there is none.
func httpGetJSON(url, bearer string, timeoutS float64) (any, error) {
	headers := [][2]string{{"Accept", "application/json"}}
	if bearer != "" {
		headers = append(headers, [2]string{"Authorization", "Bearer " + bearer})
	}
	res := httpPerform(&httpRequest{url: url, headers: headers, timeoutS: timeoutS})
	if res.net != netOK {
		why := res.err
		if why == "" {
			why = "no answer"
		}
		return nil, fmt.Errorf("could not reach %s (%s)", url, why)
	}
	if res.status < 200 || res.status >= 300 {
		return nil, fmt.Errorf("%s answered HTTP %d: %s", url, res.status, errorDetail(string(res.body)))
	}
	out := jsonLoose(string(res.body))
	if out == nil {
		return nil, fmt.Errorf("%s did not answer with JSON", url)
	}
	return out, nil
}

// parseRetryAfter reads the seconds form only: servers rarely send dates, and the caller caps the wait anyway. -1
// when there is none.
func parseRetryAfter(value string) float64 {
	if value == "" {
		return -1
	}
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return -1
	}
	return math.Max(seconds, 0)
}
