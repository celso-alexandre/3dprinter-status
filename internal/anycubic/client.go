package anycubic

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultBase    = "https://cloud-universe.anycubic.com/p/p/workbench/api"
	signInPage     = "https://uc.makeronline.com/login/oauth/authorize"
	signInClient   = "b269a3136d26ac6488bb"
	signInRedirect = "https://login"
	appID          = "f9b3528877c94d5c9c5af32245db46ef"
	appSecret      = "0cf75926606049a3937f56b0373b99fb"
	appVersion     = "2.0.0.3"
	deviceType     = "pcf"
	sessionRefused = 10001
	largestAnswer  = 8 << 20
	jobsRead       = 100
	renewalLimit   = 3
	renewalWindow  = time.Hour

	pathCode     = "/v3/public/getoauthToken"
	pathSession  = "/v3/public/loginWithAccessToken"
	pathPrinters = "/work/printer/getPrinters"
	pathJobs     = "/work/project/getProjects"
	pathJob      = "/v2/project/info"
)

var (
	ErrSignInNeeded = errors.New("sign in to Anycubic again")
	ErrOtherSignIn  = errors.New("that address is from another sign-in")
	ErrWrongAddress = errors.New("that is not the final sign-in address")
)

type refusal struct {
	path string
	code int64
}

func (r refusal) Error() string {
	return fmt.Sprintf("anycubic refused %s with code %d", r.path, r.code)
}

type Session struct {
	AccessToken string `json:"access_token"`
	Token       string `json:"token"`
	ComputerID  string `json:"computer_id"`
}

func (s Session) Expires() time.Time {
	parts := strings.Split(s.AccessToken, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Expires int64 `json:"exp"`
	}
	if json.Unmarshal(body, &claims) != nil || claims.Expires <= 0 {
		return time.Time{}
	}
	return time.Unix(claims.Expires, 0)
}

// Client may be used by several goroutines. Requests go one at a time, so that a renewed session is never renewed twice.
type Client struct {
	mutex   sync.Mutex
	files   sync.Mutex
	channel *Channel
	base    string
	http    *http.Client
	session Session
	save    func(Session) error
	renewed []time.Time
}

func New(session Session, save func(Session) error) *Client {
	return &Client{
		base:    defaultBase,
		session: session,
		save:    save,
		http: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func randomHex(size int) string {
	buffer := make([]byte, size)
	rand.Read(buffer)
	return hex.EncodeToString(buffer)
}

func NewState() string {
	return randomHex(16)
}

func SignInURL(state string) string {
	return signInPage + "?" + url.Values{
		"client_id":     {signInClient},
		"response_type": {"code"},
		"redirect_uri":  {signInRedirect},
		"scope":         {"read"},
		"state":         {state},
	}.Encode()
}

func codeFrom(address, state string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err != nil || parsed.Scheme != "https" || parsed.Host != "login" {
		return "", ErrWrongAddress
	}
	query := parsed.Query()
	if query.Get("state") != state {
		return "", ErrOtherSignIn
	}
	code := query.Get("code")
	if code == "" {
		return "", ErrWrongAddress
	}
	return code, nil
}

func signature(timestamp, nonce string) string {
	sum := md5.Sum([]byte(appID + timestamp + appVersion + appSecret + nonce + appID))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func (c *Client) send(ctx context.Context, method, path string, query url.Values, body any, token string) (json.RawMessage, error) {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(encoded)
	}
	address := c.base + path
	if len(query) > 0 {
		address += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, method, address, payload)
	if err != nil {
		return nil, fmt.Errorf("anycubic %s: cannot build the request", path)
	}
	timestamp := strconv.FormatInt(time.Now().UnixMilli(), 10)
	raw := randomHex(16)
	nonce := raw[:8] + "-" + raw[8:12] + "-4" + raw[13:16] + "-a" + raw[17:20] + "-" + raw[20:]
	for name, value := range map[string]string{
		"Accept":         "*/*",
		"Content-Type":   "application/json; charset=UTF-8",
		"XX-Device-Type": deviceType,
		"XX-IS-CN":       "0",
		"XX-LANGUAGE":    "US",
		"XX-Nonce":       nonce,
		"XX-Signature":   signature(timestamp, nonce),
		"XX-Timestamp":   timestamp,
		"XX-Version":     appVersion,
	} {
		request.Header.Set(name, value)
	}
	if token != "" {
		request.Header.Set("XX-Token", token)
	}
	response, err := c.http.Do(request)
	if err != nil {
		var failure *url.Error
		if errors.As(err, &failure) {
			err = failure.Err
		}
		return nil, fmt.Errorf("anycubic %s: %w", path, err)
	}
	defer response.Body.Close()
	var answer struct {
		Code number          `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, largestAnswer)).Decode(&answer); err != nil {
		return nil, fmt.Errorf("anycubic %s: HTTP %d without a readable answer", path, response.StatusCode)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("anycubic %s: HTTP %d", path, response.StatusCode)
	}
	if answer.Code != 1 {
		return nil, refusal{path: path, code: int64(answer.Code)}
	}
	return answer.Data, nil
}

func (c *Client) SignIn(ctx context.Context, address, state string) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	code, err := codeFrom(address, state)
	if err != nil {
		return err
	}
	data, err := c.send(ctx, http.MethodGet, pathCode, url.Values{"code": {code}}, nil, "")
	if err != nil {
		return err
	}
	var account struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
	}
	if err := json.Unmarshal(data, &account); err != nil {
		return errors.New("anycubic sent an unreadable sign-in")
	}
	token := account.AccessToken
	if token == "" {
		token = account.IDToken
	}
	if token == "" {
		return errors.New("anycubic accepted the sign-in but sent no token")
	}
	if err := c.open(ctx, token); err != nil {
		return err
	}
	c.renewed = nil
	return nil
}

func (c *Client) open(ctx context.Context, accessToken string) error {
	computer := c.session.ComputerID
	if computer == "" {
		computer = strings.ToUpper(randomHex(16))
	}
	data, err := c.send(ctx, http.MethodPost, pathSession, nil, map[string]string{
		"device_type": deviceType, "access_token": accessToken, "pc_id": computer,
	}, "")
	if err != nil {
		return err
	}
	var opened struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(data, &opened) != nil || opened.Token == "" {
		return errors.New("anycubic opened no session")
	}
	c.session = Session{AccessToken: accessToken, Token: opened.Token, ComputerID: computer}
	return c.save(c.session)
}

func (c *Client) mayRenew(now time.Time) bool {
	recent := c.renewed[:0]
	for _, moment := range c.renewed {
		if now.Sub(moment) < renewalWindow {
			recent = append(recent, moment)
		}
	}
	c.renewed = recent
	if len(recent) >= renewalLimit {
		return false
	}
	c.renewed = append(c.renewed, now)
	return true
}

func (c *Client) SignedIn() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.session.Token != ""
}

func (c *Client) Expires() time.Time {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.session.Expires()
}

func (c *Client) read(ctx context.Context, method, path string, query url.Values, body, into any) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.session.Token == "" {
		return ErrSignInNeeded
	}
	data, err := c.send(ctx, method, path, query, body, c.session.Token)
	var refused refusal
	if errors.As(err, &refused) && refused.code == sessionRefused {
		if !c.mayRenew(time.Now()) {
			return fmt.Errorf("%w: another app keeps replacing this session", ErrSignInNeeded)
		}
		if err := c.open(ctx, c.session.AccessToken); err != nil {
			if errors.As(err, &refused) {
				return fmt.Errorf("%w (%v)", ErrSignInNeeded, err)
			}
			return err
		}
		data, err = c.send(ctx, method, path, query, body, c.session.Token)
		if errors.As(err, &refused) && refused.code == sessionRefused {
			return ErrSignInNeeded
		}
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, into); err != nil {
		return fmt.Errorf("anycubic %s: unexpected answer: %w", path, err)
	}
	return nil
}

func (c *Client) token() string {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.session.Token
}

func (c *Client) printers(ctx context.Context) ([]printer, error) {
	var printers []printer
	err := c.read(ctx, http.MethodPost, pathPrinters, nil, map[string]any{
		"page": 1, "limit": 1000, "is_farm": 0, "query_status": 0, "printer_id": 0, "machine_type": 0,
		"bulk_id": 0, "query_project": 0, "sort_by": 0, "type": "FDM", "label_name": nil, "printer_ids": []int{},
		"ams_info": map[string]any{"use_ams": false, "padding2": 0, "padding1": 0, "padding": 0, "ams_box_mapping": []int{}},
	}, &printers)
	return printers, err
}

func (c *Client) Status(ctx context.Context) ([]Status, error) {
	printers, err := c.printers(ctx)
	if err != nil {
		return nil, err
	}
	var jobs []job
	query := url.Values{"page": {"1"}, "limit": {strconv.Itoa(jobsRead)}}
	if err := c.read(ctx, http.MethodGet, pathJobs, query, nil, &jobs); err != nil {
		return nil, err
	}
	result := make([]Status, 0, len(printers))
	for _, machine := range printers {
		latest := latestJob(jobs, machine.ID)
		if latest != nil && (latest.Pause != 0 || latest.PrintStatus == jobStopped) {
			var detail job
			query := url.Values{"id": {strconv.FormatInt(int64(latest.ID), 10)}}
			if err := c.read(ctx, http.MethodGet, pathJob, query, nil, &detail); err != nil {
				return nil, err
			}
			latest.ReasonID = detail.ReasonID
		}
		result = append(result, statusOf(machine, latest))
	}
	return result, nil
}
