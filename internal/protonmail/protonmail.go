// Package protonmail implements the Proton API calls and cryptography needed
// for account authentication and Proton Calendar.
package protonmail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const Version = 3

const headerAPIVersion = "X-Pm-Apiversion"

type resp struct {
	Code int
	*RawAPIError
	Details *HumanVerificationDetails `json:"Details"`
}

func (r *resp) Err() error {
	if err := r.RawAPIError; err != nil {
		return &APIError{
			Code:    r.Code,
			Message: err.Message,
			HV:      r.Details,
		}
	}
	return nil
}

type maybeError interface {
	Err() error
}

type RawAPIError struct {
	Message string `json:"Error"`
}

// HumanVerificationDetails is the challenge Proton returns with a 9001 error:
// which methods are offered and the token used to render the challenge.
//
// Ported from mathewcsims/protoxide (commit 731f77c) — see README lineage notes.
type HumanVerificationDetails struct {
	HumanVerificationMethods []string `json:"HumanVerificationMethods"`
	HumanVerificationToken   string   `json:"HumanVerificationToken"`
}

// Proton API error codes the proxy reacts to.
const (
	// CodeHumanVerificationRequired gates a login behind a CAPTCHA or similar.
	CodeHumanVerificationRequired = 9001
	// CodeInvalidRefreshToken means the stored session can no longer be refreshed.
	CodeInvalidRefreshToken = 10013
	// CodeNotFound is returned for a calendar event that does not exist.
	CodeNotFound = 2061
	// codeEventGone is returned for a batch entry whose event no longer exists.
	codeEventGone = 2501
)

// APIError is an error reported by the Proton API.
type APIError struct {
	Code    int
	Message string
	// HV is set when the API rejected the request pending human verification.
	HV *HumanVerificationDetails
}

func (err *APIError) Error() string {
	return fmt.Sprintf("[%v] %v", err.Code, err.Message)
}

// Timestamp is a Unix time as used by the Proton API.
type Timestamp int64

func (t Timestamp) Time() time.Time {
	return time.Unix(int64(t), 0)
}

// Client accesses Proton's account and calendar APIs.
type Client struct {
	// Context bounds requests to the lifetime of the owning bridge instance.
	Context    context.Context
	RootURL    string
	AppVersion string
	Debug      bool

	HTTPClient *http.Client
	// ReAuth is called when a request fails with 401 to renew the session.
	ReAuth func() error

	sessionMu   sync.RWMutex
	uid         string
	accessToken string

	reAuthMu sync.Mutex
	// ended is set once renewal reports ErrSessionExpired. Every later request
	// fails the same way, so callers keep seeing that only a new sign-in helps.
	ended atomic.Bool

	hvToken string
	hvType  string
}

func (c *Client) setSession(uid, accessToken string) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	c.uid = uid
	c.accessToken = accessToken
}

func (c *Client) session() (uid, accessToken string) {
	c.sessionMu.RLock()
	defer c.sessionMu.RUnlock()
	return c.uid, c.accessToken
}

// SetSession seeds the client with an existing authenticated session (a UID and
// access token obtained elsewhere, e.g. a logged-in browser tab), so API calls
// can be made without performing a fresh login. Used by the session-import path.
//
// Ported from mathewcsims/protoxide (commit 1064101) — see README lineage notes.
func (c *Client) SetSession(uid, accessToken string) {
	c.setSession(uid, accessToken)
}

// SetHumanVerification attaches a token the account owner obtained by completing
// Proton's challenge in their browser, so a request that returned 9001 can be
// retried. tokenType is the method completed, e.g. "captcha".
//
// Ported from mathewcsims/protoxide (commit 731f77c) — see README lineage notes.
func (c *Client) SetHumanVerification(token, tokenType string) {
	c.hvToken = token
	c.hvType = tokenType
}

// ClearHumanVerification removes the one-shot verification token after use.
func (c *Client) ClearHumanVerification() {
	c.hvToken = ""
	c.hvType = ""
}

func (c *Client) setRequestAuthorization(req *http.Request) {
	uid, accessToken := c.session()
	if uid != "" && accessToken != "" {
		req.Header.Set("X-Pm-Uid", uid)
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
}

func (c *Client) newRequest(method, path string, body io.Reader) (*http.Request, error) {
	ctx := c.Context
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, method, c.RootURL+path, body)
	if err != nil {
		return nil, err
	}

	if c.Debug {
		log.Printf(">> %v %v\n", req.Method, req.URL.Path)
	}

	req.Header.Set("X-Pm-Appversion", c.AppVersion)
	req.Header.Set(headerAPIVersion, strconv.Itoa(Version))
	c.setRequestAuthorization(req)
	if c.hvToken != "" {
		req.Header.Set("X-Pm-Human-Verification-Token", c.hvToken)
		req.Header.Set("X-Pm-Human-Verification-Token-Type", c.hvType)
	}
	return req, nil
}

func (c *Client) newJSONRequest(method, path string, body interface{}) (*http.Request, error) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return nil, err
	}
	b := buf.Bytes()

	req, err := c.newRequest(method, path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}

	if c.Debug {
		log.Print(string(b))
	}

	req.Header.Set("Content-Type", "application/json")
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(b)), nil
	}
	return req, nil
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	if c.ended.Load() {
		return nil, ErrSessionExpired
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:101.0) Gecko/20100101 Firefox/101.0")

	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return resp, err
	}

	// Check if access token has expired
	authorization, hasAuth := req.Header["Authorization"]
	canRetry := req.Body == nil || req.GetBody != nil
	if resp.StatusCode == http.StatusUnauthorized && hasAuth && c.ReAuth != nil && canRetry {
		resp.Body.Close()
		if err := c.reAuth(authorization[0]); err != nil {
			return resp, err
		}
		c.setRequestAuthorization(req) // Access token has changed
		if req.Body != nil {
			body, err := req.GetBody()
			if err != nil {
				return resp, err
			}
			req.Body = body
		}
		return c.do(req)
	}

	return resp, nil
}

// reAuth renews the session once, however many requests fail at the same
// time: later callers find the token already replaced and return at once.
func (c *Client) reAuth(staleAuthorization string) error {
	c.reAuthMu.Lock()
	defer c.reAuthMu.Unlock()

	uid, accessToken := c.session()
	if "Bearer "+accessToken != staleAuthorization {
		return nil
	}
	// Drop the expired token so the renewal request does not carry it.
	c.setSession(uid, "")
	err := c.ReAuth()
	if errors.Is(err, ErrSessionExpired) {
		c.ended.Store(true)
	}
	return err
}

func (c *Client) doJSON(req *http.Request, respData interface{}) error {
	req.Header.Set("Accept", "application/json")

	if respData == nil {
		respData = new(resp)
	}

	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if err := json.NewDecoder(resp.Body).Decode(respData); err != nil {
		return err
	}

	if c.Debug {
		log.Printf("<< %v %v", req.Method, req.URL.Path)
		log.Printf("%#v", respData)
	}

	if maybeError, ok := respData.(maybeError); ok {
		if err := maybeError.Err(); err != nil {
			log.Printf("request failed: %v %v: %v", req.Method, req.URL.String(), err)
			return err
		}
	}
	return nil
}
