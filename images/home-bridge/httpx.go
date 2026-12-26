// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// apiTimeout bounds one request that answers with a document. A transfer of
// a file has a bound of its own (transferTimeout).
const (
	apiTimeout      = 60 * time.Second
	transferTimeout = 2 * time.Hour
	// maxWait is the longest a service is waited for when it says when to
	// come back (Retry-After); maxTries is how often a request is made.
	maxWait  = 2 * time.Minute
	maxTries = 4
	// maxDocument bounds a document read into memory.
	maxDocument = 64 << 20
)

// statusError is an answer of a service that is not the one asked for.
type statusError struct {
	Method string
	Host   string
	Code   int
	Body   string
}

func (e *statusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("%s at %s answered %d", e.Method, e.Host, e.Code)
	}
	return fmt.Sprintf("%s at %s answered %d: %s", e.Method, e.Host, e.Code, e.Body)
}

// statusOf is the status of an answer that was an error; 0 where the error
// is of another sort.
func statusOf(err error) int {
	var se *statusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

// api asks the outside service: with the person's credential, with a bound
// on every request, and coming back when the service says to.
type api struct {
	// HTTP follows no redirect: where one is expected the caller follows it.
	HTTP *http.Client
	// Sleep waits, or ends with the context; tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error
}

func newAPI() *api {
	return &api{HTTP: newHTTPClient()}
}

// newHTTPClient is a client that follows no redirect and has no bound of its
// own: every request carries a context with one.
func newHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 2 * time.Minute
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (a *api) sleep(ctx context.Context, d time.Duration) error {
	if a.Sleep != nil {
		return a.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// retryAfter is how long a 429 or 503 asks to be left alone.
func retryAfter(resp *http.Response) time.Duration {
	d := 5 * time.Second
	if v := resp.Header.Get("Retry-After"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
			d = time.Duration(n) * time.Second
		} else if at, err := http.ParseTime(v); err == nil {
			d = time.Until(at)
		}
	}
	if d < 0 {
		d = 0
	}
	if d > maxWait {
		d = maxWait
	}
	return d
}

// open makes a GET and returns its answer whatever its status, coming back
// after a 429 or 503. token may be empty: then the request carries no
// credential (an address that is its own credential). The caller closes the
// body and bounds the context.
func (a *api) open(ctx context.Context, target, token string, header http.Header) (*http.Response, error) {
	for try := 1; ; try++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := a.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) || try == maxTries {
			return resp, nil
		}
		wait := retryAfter(resp)
		drain(resp)
		if err := a.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// getJSON asks for a document and reads it into out.
func (a *api) getJSON(ctx context.Context, target, token string, header http.Header, out any) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout+maxWait*(maxTries-1))
	defer cancel()
	resp, err := a.open(ctx, target, token, header)
	if err != nil {
		return err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return answered(resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDocument)).Decode(out); err != nil {
		return fmt.Errorf("the answer of %s was not read: %w", resp.Request.URL.Host, err)
	}
	return nil
}

// send makes a request with a short body, which is sent again after a 429
// or 503, and returns the answer whatever its status. The caller closes the
// body and bounds the context.
func (a *api) send(ctx context.Context, method, target, token string, header http.Header, body []byte) (*http.Response, error) {
	for try := 1; ; try++ {
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := a.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) || try == maxTries {
			return resp, nil
		}
		wait := retryAfter(resp)
		drain(resp)
		if err := a.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// sendJSON writes a document (in; nil sends no body) and reads the answer
// into out where one is wanted. An answer outside the 200s is an error.
func (a *api) sendJSON(ctx context.Context, method, target, token string, header http.Header, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout+maxWait*(maxTries-1))
	defer cancel()
	var body []byte
	h := http.Header{}
	for k, v := range header {
		h[k] = v
	}
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = encoded
		h.Set("Content-Type", "application/json")
	}
	resp, err := a.send(ctx, method, target, token, h, body)
	if err != nil {
		return err
	}
	defer drain(resp)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return answered(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDocument)).Decode(out); err != nil {
		return fmt.Errorf("the answer of %s was not read: %w", resp.Request.URL.Host, err)
	}
	return nil
}

// upload sends content as it comes, once: a stream cannot be sent again.
// The caller closes the answer's body and bounds the context.
func (a *api) upload(ctx context.Context, method, target, token string, header http.Header, body io.Reader, length int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = length
	if length == 0 {
		req.Body = http.NoBody
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return a.HTTP.Do(req)
}

// answered is an answer as an error, with the start of what it said.
func answered(resp *http.Response) *statusError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return &statusError{
		Method: resp.Request.Method,
		Host:   resp.Request.URL.Host,
		Code:   resp.StatusCode,
		Body:   strings.Join(strings.Fields(string(body)), " "),
	}
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
}

// short is the start of the hash of s: a name that is stable, safe anywhere
// and tells nothing.
func short(s string, n int) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:n]
}
