// Package solix implements a minimal Anker SOLIX Cloud REST client, ECDH
// login encryption, telemetry derivation, and schedule payload construction.
package solix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	BaseURLEU = "https://ankerpower-api-eu.anker.com"
	BaseURLUS = "https://ankerpower-api.anker.com"

	PathLogin            = "/passport/login"
	PathGetSiteList      = "/power_service/v1/site/get_site_list"
	PathGetScenInfo      = "/power_service/v1/site/get_scen_info"
	PathGetSiteDevParam  = "/power_service/v1/site/get_site_device_param"
	PathSetSiteDevParam  = "/power_service/v1/site/set_site_device_param"
	PathGetBindDevices   = "/power_service/v1/app/get_relate_and_bind_devices"
	PathGetUpgradeRecord = "/power_service/v1/app/get_upgrade_record"
	PathOAuthKeyExchange = "/v1/openapi/oauth/key/exchange"
)

// AuthError indicates an authentication failure or cloud session kickout
// (such as concurrent login from another client). Callers should back off
// exponentially rather than tight-looping logins.
type AuthError struct {
	HTTPStatus int
	APICode    int
	Message    string
	Err        error
}

func (e *AuthError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("solix auth error (http=%d code=%d): %s: %v", e.HTTPStatus, e.APICode, e.Message, e.Err)
	}
	return fmt.Sprintf("solix auth error (http=%d code=%d): %s", e.HTTPStatus, e.APICode, e.Message)
}

func (e *AuthError) Unwrap() error { return e.Err }

// APIError represents a non-zero business error returned by Anker Cloud.
type APIError struct {
	Path    string
	Code    int
	Message string
	TraceID string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("solix api error on %s (code=%d trace=%s): %s", e.Path, e.Code, e.TraceID, e.Message)
}

// ClientOptions configures a Cloud REST API client.
type ClientOptions struct {
	Email             string
	Password          string
	Country           string
	BaseURL           string // optional explicit override; derived from Country when empty
	HTTPClient        *http.Client
	Timeout           time.Duration
	Now               func() time.Time
	EncryptionHandler EncryptionHandler
	OnRequest         func(path string)
}

// Client is a stateless-disk (in-memory token cached) Anker SOLIX Cloud REST client.
type Client struct {
	email      string
	password   string
	country    string
	httpClient *http.Client
	now        func() time.Time
	enc        EncryptionHandler
	onRequest  func(path string)

	loginMu sync.Mutex

	mu            sync.RWMutex
	baseURL       string
	baseURLPinned bool
	authToken     string
	userID        string
	gtoken        string
	expiresAt     time.Time
}

// NewClient creates a new Anker SOLIX Cloud REST client.
func NewClient(opts ClientOptions) *Client {
	country := strings.ToUpper(strings.TrimSpace(opts.Country))
	if country == "" {
		country = "DE"
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	baseURLPinned := baseURL != ""
	if baseURL == "" {
		baseURL = BaseURLForCountry(country)
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		timeout := opts.Timeout
		if timeout <= 0 {
			timeout = 15 * time.Second
		}
		httpClient = &http.Client{Timeout: timeout}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	enc := opts.EncryptionHandler
	if enc == nil {
		enc = NoopEncryptionHandler{}
	}
	return &Client{
		email:         opts.Email,
		password:      opts.Password,
		country:       country,
		httpClient:    httpClient,
		now:           nowFn,
		enc:           enc,
		onRequest:     opts.OnRequest,
		baseURL:       baseURL,
		baseURLPinned: baseURLPinned,
	}
}

// BaseURLForCountry selects Anker's EU or US/global Cloud API endpoint.
func BaseURLForCountry(country string) string {
	switch strings.ToUpper(strings.TrimSpace(country)) {
	case "US", "CA", "MX", "AU", "NZ", "JP":
		return BaseURLUS
	default:
		return BaseURLEU
	}
}

// InvalidateToken clears the in-memory auth token so the next request re-authenticates.
func (c *Client) InvalidateToken() {
	c.mu.Lock()
	c.authToken = ""
	c.userID = ""
	c.gtoken = ""
	c.expiresAt = time.Time{}
	c.mu.Unlock()
}

// HasValidToken reports whether a non-expired auth token is cached in memory.
func (c *Client) HasValidToken() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.authToken == "" || c.gtoken == "" {
		return false
	}
	if !c.expiresAt.IsZero() && !c.now().Before(c.expiresAt.Add(-2*time.Minute)) {
		return false
	}
	return true
}

// Login authenticates against POST /passport/login and caches auth_token + gtoken in memory.
// Concurrent Login calls are serialized to prevent self-kickout on Anker Cloud.
func (c *Client) Login(ctx context.Context) error {
	c.loginMu.Lock()
	defer c.loginMu.Unlock()
	return c.loginLocked(ctx)
}

func (c *Client) ensureAuthenticated(ctx context.Context, failedToken string) error {
	if failedToken == "" && c.HasValidToken() {
		return nil
	}
	c.loginMu.Lock()
	defer c.loginMu.Unlock()

	// Another goroutine may have already refreshed the token while we waited.
	if c.HasValidToken() {
		if failedToken == "" || c.currentToken() != failedToken {
			return nil
		}
	}
	if failedToken != "" {
		c.InvalidateToken()
	}
	return c.loginLocked(ctx)
}

func (c *Client) loginLocked(ctx context.Context) error {
	pubHex, encPassword, err := EncryptLoginPassword(c.password)
	if err != nil {
		return &AuthError{Message: "encrypt login password", Err: err}
	}

	now := c.now()
	_, tzOffsetSec := now.Zone()
	payload := map[string]any{
		"ab": c.country,
		"client_secret_info": map[string]string{
			"public_key": pubHex,
		},
		"enc":         0,
		"email":       c.email,
		"password":    encPassword,
		"time_zone":   tzOffsetSec * 1000,
		"transaction": strconv.FormatInt(now.UnixMilli(), 10),
	}

	var resp APIResponse[LoginData]
	status, err := c.doJSON(ctx, PathLogin, payload, false, &resp)
	if err != nil {
		var authErr *AuthError
		if errors.As(err, &authErr) {
			return authErr
		}
		return &AuthError{HTTPStatus: status, Message: "passport/login request failed", Err: err}
	}
	if resp.Code != 0 {
		return &AuthError{HTTPStatus: status, APICode: resp.Code, Message: resp.Msg}
	}

	// Anker may return a region redirect domain without an auth_token on first login.
	if !c.baseURLPinned && resp.Data.AuthToken == "" && resp.Data.Domain != "" {
		redirectBase := normalizeDomainURL(resp.Data.Domain)
		if redirectBase != "" && redirectBase != c.currentBaseURL() {
			c.mu.Lock()
			c.baseURL = redirectBase
			c.mu.Unlock()
			var redirectResp APIResponse[LoginData]
			status, err = c.doJSON(ctx, PathLogin, payload, false, &redirectResp)
			if err != nil {
				var authErr *AuthError
				if errors.As(err, &authErr) {
					return authErr
				}
				return &AuthError{HTTPStatus: status, Message: "passport/login after region redirect failed", Err: err}
			}
			if redirectResp.Code != 0 {
				return &AuthError{HTTPStatus: status, APICode: redirectResp.Code, Message: redirectResp.Msg}
			}
			resp = redirectResp
		}
	}

	if resp.Data.AuthToken == "" || resp.Data.UserID == "" {
		return &AuthError{HTTPStatus: status, APICode: resp.Code, Message: "passport/login returned empty auth_token or user_id"}
	}

	var exp time.Time
	if resp.Data.TokenExpiresAt.Set && resp.Data.TokenExpiresAt.Value > 0 {
		rawExp := resp.Data.TokenExpiresAt.Value
		if rawExp > 1e12 {
			exp = time.UnixMilli(rawExp)
		} else {
			exp = time.Unix(rawExp, 0)
		}
	}

	c.mu.Lock()
	c.authToken = resp.Data.AuthToken
	c.userID = resp.Data.UserID
	c.gtoken = ComputeGToken(resp.Data.UserID)
	c.expiresAt = exp
	if !c.baseURLPinned && resp.Data.Domain != "" {
		if normalized := normalizeDomainURL(resp.Data.Domain); normalized != "" {
			c.baseURL = normalized
		}
	}
	c.mu.Unlock()
	return nil
}

func (c *Client) currentToken() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.authToken
}

// GetSiteList fetches POST /power_service/v1/site/get_site_list.
func (c *Client) GetSiteList(ctx context.Context) ([]SiteSummary, error) {
	resp, err := doAuthenticated[SiteListData](ctx, c, PathGetSiteList, map[string]any{})
	if err != nil {
		return nil, err
	}
	return resp.Data.SiteList, nil
}

// GetScenInfo fetches POST /power_service/v1/site/get_scen_info.
func (c *Client) GetScenInfo(ctx context.Context, siteID string) (ScenInfo, error) {
	resp, err := doAuthenticated[ScenInfo](ctx, c, PathGetScenInfo, map[string]any{"site_id": siteID})
	if err != nil {
		return ScenInfo{}, err
	}
	return resp.Data, nil
}

// GetBindDevices fetches POST /power_service/v1/app/get_relate_and_bind_devices
// to retrieve device metadata including device_sw_version.
func (c *Client) GetBindDevices(ctx context.Context) ([]BindDevice, error) {
	resp, err := doAuthenticated[BindDevicesData](ctx, c, PathGetBindDevices, map[string]any{})
	if err != nil {
		return nil, err
	}
	return resp.Data.Data, nil
}

// GetUpgradeRecord fetches POST /power_service/v1/app/get_upgrade_record
// (type=1 for a Solarbank device) as a firmware-version fallback when
// get_scen_info and get_relate_and_bind_devices do not expose firmware.
func (c *Client) GetUpgradeRecord(ctx context.Context, deviceSN string) ([]UpgradeRecord, error) {
	resp, err := doAuthenticated[UpgradeRecordData](ctx, c, PathGetUpgradeRecord, map[string]any{
		"device_sn": deviceSN,
		"type":      1,
	})
	if err != nil {
		return nil, err
	}
	return resp.Data.UpgradeRecordList, nil
}

// GetScheduleParam fetches param_type="6" from get_site_device_param.
func (c *Client) GetScheduleParam(ctx context.Context, siteID string) (ScheduleParam, error) {
	raw, err := c.getRawDeviceParam(ctx, siteID, "6")
	if err != nil {
		return ScheduleParam{}, err
	}
	var sched ScheduleParam
	if err := json.Unmarshal(raw, &sched); err != nil {
		return ScheduleParam{}, fmt.Errorf("decode param_type=6 schedule JSON: %w", err)
	}
	return sched, nil
}

// GetStationParam fetches param_type="18" from get_site_device_param.
func (c *Client) GetStationParam(ctx context.Context, siteID string) (StationParam, error) {
	raw, err := c.getRawDeviceParam(ctx, siteID, "18")
	if err != nil {
		return StationParam{}, err
	}
	var station StationParam
	if err := json.Unmarshal(raw, &station); err != nil {
		return StationParam{}, fmt.Errorf("decode param_type=18 station JSON: %w", err)
	}
	return station, nil
}

// SetScheduleParam sends POST /power_service/v1/site/set_site_device_param with
// param_type="6", cmd=17, and compact JSON string paramData.
func (c *Client) SetScheduleParam(ctx context.Context, siteID, paramData string) error {
	payload := map[string]any{
		"site_id":    siteID,
		"param_type": "6",
		"cmd":        17,
		"param_data": paramData,
	}
	_, err := doAuthenticated[json.RawMessage](ctx, c, PathSetSiteDevParam, payload)
	return err
}

func (c *Client) getRawDeviceParam(ctx context.Context, siteID, paramType string) ([]byte, error) {
	resp, err := doAuthenticated[DeviceParamData](ctx, c, PathGetSiteDevParam, map[string]any{
		"site_id":    siteID,
		"param_type": paramType,
	})
	if err != nil {
		return nil, err
	}
	return unwrapParamData(resp.Data.ParamData)
}

// unwrapParamData handles param_data encoded either as a JSON string containing
// JSON (the standard Anker format) or as a direct JSON object.
func unwrapParamData(raw json.RawMessage) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return []byte("{}"), nil
	}
	if trimmed[0] == '"' {
		var inner string
		if err := json.Unmarshal(trimmed, &inner); err != nil {
			return nil, fmt.Errorf("unquote param_data string: %w", err)
		}
		inner = strings.TrimSpace(inner)
		if inner == "" {
			return []byte("{}"), nil
		}
		return []byte(inner), nil
	}
	return trimmed, nil
}

func doAuthenticated[T any](ctx context.Context, c *Client, path string, payload any) (APIResponse[T], error) {
	if err := c.ensureAuthenticated(ctx, ""); err != nil {
		return APIResponse[T]{}, err
	}

	for attempt := range 2 {
		usedToken := c.currentToken()
		var resp APIResponse[T]
		status, err := c.doJSON(ctx, path, payload, true, &resp)
		if err != nil {
			var authErr *AuthError
			if errors.As(err, &authErr) {
				if attempt == 0 {
					if loginErr := c.ensureAuthenticated(ctx, usedToken); loginErr != nil {
						return APIResponse[T]{}, loginErr
					}
					continue
				}
				c.InvalidateToken()
			}
			return APIResponse[T]{}, err
		}

		if resp.Code == 0 {
			return resp, nil
		}
		if isAuthErrorCode(resp.Code) {
			if attempt == 0 {
				if loginErr := c.ensureAuthenticated(ctx, usedToken); loginErr != nil {
					return APIResponse[T]{}, loginErr
				}
				continue
			}
			c.InvalidateToken()
			return APIResponse[T]{}, &AuthError{HTTPStatus: status, APICode: resp.Code, Message: resp.Msg}
		}
		return APIResponse[T]{}, &APIError{Path: path, Code: resp.Code, Message: resp.Msg, TraceID: resp.TraceID}
	}
	return APIResponse[T]{}, &AuthError{Message: "authentication retry exhausted"}
}

func (c *Client) doJSON(ctx context.Context, path string, payload any, authenticated bool, out any) (int, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("marshal request %s: %w", path, err)
	}

	var extraHeaders map[string]string
	if c.enc.Enabled() {
		bodyBytes, extraHeaders, err = c.enc.EncryptRequest(ctx, path, bodyBytes)
		if err != nil {
			return 0, fmt.Errorf("encrypt request %s: %w", path, err)
		}
	}

	if c.onRequest != nil {
		c.onRequest(path)
	}

	url := c.currentBaseURL() + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, fmt.Errorf("build request %s: %w", path, err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Model-Type", "DESKTOP")
	req.Header.Set("App-Name", "anker_power")
	req.Header.Set("Os-Type", "android")
	req.Header.Set("Country", c.country)
	req.Header.Set("Timezone", formatGMTTimezone(c.now()))

	if authenticated {
		c.mu.RLock()
		token := c.authToken
		gtoken := c.gtoken
		c.mu.RUnlock()
		req.Header.Set("X-Auth-Token", token)
		req.Header.Set("Gtoken", gtoken)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("http post %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read response %s: %w", path, err)
	}

	if resp.StatusCode == http.StatusUnauthorized {
		return resp.StatusCode, &AuthError{HTTPStatus: resp.StatusCode, Message: "HTTP 401 unauthorized"}
	}
	if resp.StatusCode == 463 {
		if err := c.enc.HandleKeyExchange(ctx, nil); err != nil {
			return resp.StatusCode, fmt.Errorf("http 463 on %s: %w", path, err)
		}
		return resp.StatusCode, fmt.Errorf("http 463 on %s requires retry with encrypted transport", path)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(respBody))
		if len(snippet) > 256 {
			cut := 256
			for cut > 0 && !utf8.RuneStart(snippet[cut]) {
				cut--
			}
			snippet = snippet[:cut] + "..."
		}
		return resp.StatusCode, fmt.Errorf("http %d on %s: %s", resp.StatusCode, path, snippet)
	}

	if c.enc.Enabled() {
		respBody, err = c.enc.DecryptResponse(ctx, path, respBody)
		if err != nil {
			return resp.StatusCode, fmt.Errorf("decrypt response %s: %w", path, err)
		}
	}

	if err := json.Unmarshal(respBody, out); err != nil {
		return resp.StatusCode, fmt.Errorf("decode response %s: %w", path, err)
	}
	return resp.StatusCode, nil
}

func (c *Client) currentBaseURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.baseURL
}

func formatGMTTimezone(t time.Time) string {
	_, offset := t.Zone()
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	hours := offset / 3600
	mins := (offset % 3600) / 60
	return fmt.Sprintf("GMT%s%02d:%02d", sign, hours, mins)
}

func normalizeDomainURL(domain string) string {
	d := strings.TrimSpace(domain)
	if d == "" {
		return ""
	}
	if strings.HasPrefix(d, "http://") || strings.HasPrefix(d, "https://") {
		return strings.TrimRight(d, "/")
	}
	return "https://" + strings.TrimRight(d, "/")
}

// isAuthErrorCode recognizes Anker Cloud session expiry / concurrent login
// kickout business codes.
func isAuthErrorCode(code int) bool {
	switch code {
	case 401, 10000, 21105, 26050, 26052, 26055:
		return true
	default:
		return false
	}
}
