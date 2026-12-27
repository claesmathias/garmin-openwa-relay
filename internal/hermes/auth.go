package garminmessenger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultHermesBase is the default Hermes API base URL.
	DefaultHermesBase = "https://hermes.inreachapp.com"

	// RegistrationAPIKey is the registration API key used by the Android app.
	RegistrationAPIKey = "?E2PFAzUzKx!S&1k1D"

	// DefaultPnsHandle is a placeholder FCM registration token used during
	// OTP registration when no real FCM token is available. It is overridden
	// by WithPnsHandle when the client has registered with FCM.
	DefaultPnsHandle = "cXr1bp_PSqaKHFG8W4vLHi:APA91bH8kL2xNmQpZ9vYtD5n3R7fUwXoEjKm4sCgBpV6qI0hA1dWzOyFuN8rT3lMxJvQ2bGnYk9wRcHiP7eDsUaZoL5fXtW4mBjK0vNq6SyRgCpAhD1iOuE3wTlMx"

	// PnsEnvironment is the push notification environment.
	PnsEnvironment = "Production"

	// tokenExpiryBuffer is the number of seconds before expiry to trigger refresh.
	tokenExpiryBuffer = 60
)

// APIError represents an HTTP error from the Hermes API.
type APIError struct {
	StatusCode int
	Status     string
	Body       string
	URL        string
	Method     string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: %d %s: %s", e.Method, e.URL, e.StatusCode, e.Status, e.Body)
}

// HermesAuthOption configures HermesAuth.
type HermesAuthOption func(*HermesAuth)

// WithHermesBase sets the base URL for the Hermes API.
func WithHermesBase(base string) HermesAuthOption {
	return func(a *HermesAuth) {
		a.HermesBase = strings.TrimRight(base, "/")
	}
}

// WithSessionDir sets the directory for credential storage.
func WithSessionDir(dir string) HermesAuthOption {
	return func(a *HermesAuth) {
		a.SessionDir = dir
	}
}

// WithHTTPClient sets a custom HTTP client.
func WithHTTPClient(client *http.Client) HermesAuthOption {
	return func(a *HermesAuth) {
		a.httpClient = client
	}
}

// WithLogger sets a custom logger.
func WithLogger(logger *slog.Logger) HermesAuthOption {
	return func(a *HermesAuth) {
		a.logger = logger
	}
}

// WithPnsHandle overrides the FCM token used during registration.
func WithPnsHandle(handle string) HermesAuthOption {
	return func(a *HermesAuth) {
		a.pnsHandle = handle
	}
}

// HermesAuth manages the full authentication lifecycle for Hermes messaging API.
type HermesAuth struct {
	HermesBase   string
	SessionDir   string
	AccessToken  string
	RefreshToken string
	InstanceID   string
	ExpiresAt    float64 // Unix timestamp
	pnsHandle    string

	httpClient *http.Client
	logger     *slog.Logger
	mu         sync.Mutex

	refreshedAt time.Time // when the tokens last came from Garmin
	unsaved     bool      // the tokens in memory are newer than the saved ones
	saveTried   time.Time
}

// NewHermesAuth creates a new HermesAuth with the given options.
func NewHermesAuth(opts ...HermesAuthOption) *HermesAuth {
	a := &HermesAuth{
		HermesBase: DefaultHermesBase,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		logger:     slog.Default(),
		pnsHandle:  DefaultPnsHandle,
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// RequestOTP requests an SMS OTP code for the given phone number.
func (a *HermesAuth) RequestOTP(ctx context.Context, phone, deviceName string) (*OtpRequest, error) {
	a.logger.Debug("Requesting SMS OTP", "phone", phone)

	url := a.HermesBase + "/Registration/App"
	body := NewAppRegistrationBody{
		SmsNumber: phone,
		Platform:  "android", // Android-native FCM
	}
	bodyBytes, _ := json.Marshal(body)

	headers := http.Header{
		"RegistrationApiKey": {RegistrationAPIKey},
		"Api-Version":        {"1.0"},
		"Content-Type":       {"application/json"},
	}

	resp, err := a.doRequest(ctx, "POST", url, headers, bodyBytes)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == 409 {
		a.logger.Warn("Previous OTP request still active, waiting 30s")
		select {
		case <-time.After(30 * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		resp.Body.Close()
		resp, err = a.doRequest(ctx, "POST", url, headers, bodyBytes)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
	}

	if err := checkResponse(resp); err != nil {
		return nil, err
	}

	var otpResp NewAppRegistrationResponse
	if err := json.NewDecoder(resp.Body).Decode(&otpResp); err != nil {
		return nil, fmt.Errorf("decoding OTP response: %w", err)
	}

	a.logger.Debug("OTP requested", "requestId", otpResp.RequestID)

	return &OtpRequest{
		RequestID:         otpResp.RequestID,
		PhoneNumber:       phone,
		DeviceName:        deviceName,
		ValidUntil:        otpResp.ValidUntil,
		AttemptsRemaining: otpResp.AttemptsRemaining,
	}, nil
}

// ConfirmOTP confirms registration with the SMS OTP code.
func (a *HermesAuth) ConfirmOTP(ctx context.Context, otpReq *OtpRequest, otpCode string) error {
	a.logger.Debug("Confirming OTP")

	url := a.HermesBase + "/Registration/App/Confirm"
	body := ConfirmAppRegistrationBody{
		RequestID:        otpReq.RequestID,
		SmsNumber:        otpReq.PhoneNumber,
		VerificationCode: otpCode,
		Platform:         "android", // Android-native FCM
		PnsHandle:        a.pnsHandle,
		PnsEnvironment:   PnsEnvironment,
		AppDescription:   otpReq.DeviceName,
		OptInForSms:      true,
	}
	bodyBytes, _ := json.Marshal(body)

	headers := http.Header{
		"RegistrationApiKey": {RegistrationAPIKey},
		"Api-Version":        {"1.0"},
		"Content-Type":       {"application/json"},
	}

	resp, err := a.doRequest(ctx, "POST", url, headers, bodyBytes)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if err := checkResponse(resp); err != nil {
		return err
	}

	var reg AppRegistrationResponse
	if err := json.NewDecoder(resp.Body).Decode(&reg); err != nil {
		return fmt.Errorf("decoding registration response: %w", err)
	}

	if reg.AccessAndRefreshToken.AccessToken == "" || reg.AccessAndRefreshToken.RefreshToken == "" || reg.InstanceID == "" {
		return errors.New("the code was accepted, but the answer holds no complete login")
	}

	a.logger.Debug("Registration successful", "instanceId", reg.InstanceID)
	a.mu.Lock()
	defer a.mu.Unlock()
	defer lockSession(a.credsPath())()
	a.setCredentials(reg.InstanceID, &reg.AccessAndRefreshToken)
	if err := a.saveCredentials(); err != nil {
		return fmt.Errorf("the login worked but could not be saved: %w", err)
	}
	return nil
}

// PnsHandle returns the current PNS handle value.
func (a *HermesAuth) PnsHandle() string {
	return a.pnsHandle
}

// GetRegistrations lists all registered devices/apps for the current account.
func (a *HermesAuth) GetRegistrations(ctx context.Context) (map[string]interface{}, error) {
	url := a.HermesBase + "/Registration"

	headers, err := a.Headers(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting auth headers: %w", err)
	}
	headers.Set("Api-Version", "1.0")

	resp, err := a.doRequest(ctx, "GET", url, headers, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if err := checkResponse(resp); err != nil {
		return nil, fmt.Errorf("getting registrations: %w", err)
	}

	var registrations map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&registrations); err != nil {
		return nil, fmt.Errorf("decoding registrations: %w", err)
	}

	return registrations, nil
}

// DeleteAppRegistration deletes a specific app registration by instance ID.
func (a *HermesAuth) DeleteAppRegistration(ctx context.Context, instanceID string) error {
	a.logger.Debug("Deleting app registration", "instanceId", instanceID)

	reqURL := a.HermesBase + "/Registration/App/" + url.PathEscape(instanceID)

	headers, err := a.Headers(ctx)
	if err != nil {
		return fmt.Errorf("getting auth headers: %w", err)
	}
	headers.Set("Api-Version", "1.0")

	resp, err := a.doRequest(ctx, "DELETE", reqURL, headers, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("delete app registration: HTTP %d: %s", resp.StatusCode, string(body))
	}

	a.logger.Debug("App registration deleted successfully")
	return nil
}

// DeleteUserRegistration deletes the entire user registration (all devices/apps).
func (a *HermesAuth) DeleteUserRegistration(ctx context.Context) error {
	a.logger.Warn("Deleting entire user registration - this will remove ALL devices/apps")

	url := a.HermesBase + "/Registration/User"

	headers, err := a.Headers(ctx)
	if err != nil {
		return fmt.Errorf("getting auth headers: %w", err)
	}
	headers.Set("Api-Version", "1.0")

	resp, err := a.doRequest(ctx, "DELETE", url, headers, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("delete user registration: HTTP %d: %s", resp.StatusCode, string(body))
	}

	a.logger.Debug("User registration deleted successfully")
	return nil
}

// UpdatePnsHandle sends a PATCH to Registration/App to update the FCM push notification token.
func (a *HermesAuth) UpdatePnsHandle(ctx context.Context, pnsHandle string) error {
	a.logger.Debug("Updating PNS handle")

	url := a.HermesBase + "/Registration/App"
	body := UpdateAppPnsHandleBody{
		PnsHandle:      pnsHandle,
		PnsEnvironment: PnsEnvironment,
		AppDescription: "garmin-messenger",
	}
	bodyBytes, _ := json.Marshal(body)

	headers, err := a.Headers(ctx)
	if err != nil {
		return fmt.Errorf("getting auth headers: %w", err)
	}
	headers.Set("Api-Version", "1.0")
	headers.Set("Content-Type", "application/json")

	resp, err := a.doRequest(ctx, "PATCH", url, headers, bodyBytes)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if err := checkResponse(resp); err != nil {
		return fmt.Errorf("updating PNS handle: %w", err)
	}

	a.logger.Debug("PNS handle updated successfully")
	return nil
}

// Resume restores credentials from disk. If the token is expired, it refreshes.
func (a *HermesAuth) Resume(ctx context.Context) error {
	credsPath := a.credsPath()
	if credsPath == "" {
		return fmt.Errorf("no session directory configured")
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	creds, err := readCredentials(credsPath)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no saved credentials found at %s: call RequestOTP() + ConfirmOTP() first", credsPath)
	}
	if err != nil {
		return fmt.Errorf("reading the saved credentials: %w", err)
	}
	a.useCredentials(creds)

	a.logger.Debug("Resumed credentials",
		"instanceId", a.InstanceID,
		"expiresAt", time.Unix(int64(a.ExpiresAt), 0).Format(time.RFC3339),
		"expiresIn", fmt.Sprintf("%.0fs", a.ExpiresAt-float64(time.Now().Unix())),
	)

	if a.TokenExpired() {
		return a.refreshHermesTokenLocked(ctx)
	}

	return nil
}

// Headers returns auth headers for Hermes REST API requests.
// It automatically refreshes expired tokens.
func (a *HermesAuth) Headers(ctx context.Context) (http.Header, error) {
	token, err := a.AccessTokenFactory(ctx)
	if err != nil {
		return nil, err
	}

	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	h.Set("Api-Version", "2.0")
	return h, nil
}

// TokenExpired returns true if the access token is expired or missing.
func (a *HermesAuth) TokenExpired() bool {
	if a.AccessToken == "" {
		return true
	}
	return float64(time.Now().Unix()) >= a.ExpiresAt-tokenExpiryBuffer
}

// TokenExpires returns when the current access token expires.
func (a *HermesAuth) TokenExpires() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Unix(int64(a.ExpiresAt), 0)
}

// RefreshHermesToken refreshes the Hermes access token.
func (a *HermesAuth) RefreshHermesToken(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.refreshHermesTokenLocked(ctx)
}

// refreshHermesTokenLocked gets new tokens. Garmin may accept each refresh
// token only once, so that a new one must not get lost, and that others using
// the same saved session (a relay that is stopping, the check command, a new
// login) are taken into account.
func (a *HermesAuth) refreshHermesTokenLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	defer lockSession(a.credsPath())()
	if a.adoptSaved() && !a.TokenExpired() {
		return nil
	}
	err := a.requestRefresh(ctx)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode < 500 && a.adoptSaved() {
		// Another process was first.
		if !a.TokenExpired() {
			return nil
		}
		err = a.requestRefresh(ctx)
	}
	return err
}

// adoptSaved takes over the saved tokens if they are newer than ours and for
// the same account.
func (a *HermesAuth) adoptSaved() bool {
	if a.credsPath() == "" || a.unsaved {
		return false
	}
	saved, err := readCredentials(a.credsPath())
	if err != nil || saved.AccessToken == "" || saved.RefreshToken == "" || saved.InstanceID == "" ||
		saved.ExpiresAt < a.ExpiresAt || saved.RefreshToken == a.RefreshToken || saved.AccessToken == a.AccessToken {
		return false
	}
	ours, theirs := TokenPhone(a.AccessToken), TokenPhone(saved.AccessToken)
	if ours != "" && theirs != "" {
		if !SamePhone(ours, theirs) {
			return false
		}
	} else if saved.InstanceID != a.InstanceID {
		return false
	}
	a.logger.Debug("Using newer saved Garmin credentials")
	a.useCredentials(saved)
	return true
}

func (a *HermesAuth) requestRefresh(ctx context.Context) error {
	if a.RefreshToken == "" || a.InstanceID == "" {
		return fmt.Errorf("no refresh token / instance ID: call RequestOTP() + ConfirmOTP() first")
	}

	a.logger.Debug("Refreshing Hermes token")

	url := a.HermesBase + "/Registration/App/Refresh"
	body := RefreshAuthBody{
		RefreshToken: a.RefreshToken,
		InstanceID:   a.InstanceID,
	}
	bodyBytes, _ := json.Marshal(body)

	headers := http.Header{
		"Api-Version":  {"1.0"},
		"Content-Type": {"application/json"},
	}

	// Once sent, the answer is waited for even if the caller gives up: the old
	// refresh token may be worthless by then.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	resp, err := a.doRequest(ctx, "POST", url, headers, bodyBytes)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if err := checkResponse(resp); err != nil {
		return err
	}

	var reg AppRegistrationResponse
	if err := json.NewDecoder(resp.Body).Decode(&reg); err != nil {
		return fmt.Errorf("decoding refresh response: %w", err)
	}
	tokens := reg.AccessAndRefreshToken
	if tokens.AccessToken == "" {
		return errors.New("the refresh response has no access token")
	}
	if tokens.RefreshToken == "" { // not replaced: the old one stays valid
		tokens.RefreshToken = a.RefreshToken
	}
	if reg.InstanceID == "" {
		reg.InstanceID = a.InstanceID
	}
	a.setCredentials(reg.InstanceID, &tokens)
	a.saveRefreshed()
	a.logger.Info("Garmin token refreshed", "account", TokenPhone(a.AccessToken),
		"token_expires", time.Unix(int64(a.ExpiresAt), 0).Format(time.RFC3339))
	return nil
}

// saveRefreshed saves refreshed tokens, unless the session directory holds
// another login by now: the relay is about to restart on that one.
func (a *HermesAuth) saveRefreshed() {
	path := a.credsPath()
	if path == "" {
		return
	}
	if saved, err := readCredentials(path); err == nil && saved.AccessToken != "" {
		phone := TokenPhone(saved.AccessToken)
		if phone != "" && !SamePhone(phone, TokenPhone(a.AccessToken)) {
			a.logger.Warn("The saved Garmin session is now for another account; not overwriting it", "saved", phone)
			a.unsaved = false
			return
		}
		if saved.InstanceID != "" && saved.InstanceID != a.InstanceID {
			a.logger.Info("There is a newer Garmin login for this account; not overwriting it")
			a.unsaved = false
			return
		}
	}
	a.saveTried = time.Now()
	if err := a.saveCredentials(); err != nil {
		a.unsaved = true
		a.logger.Error("Could not save the Garmin login; a restart now may need a new SMS login. Trying again", "error", err)
	}
}

// rejectToken is called when Garmin refused token before it expired. It
// reports whether trying again with a new one makes sense.
func (a *HermesAuth) rejectToken(token string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.AccessToken != token {
		return true
	}
	if time.Since(a.refreshedAt) < rejectInterval || a.RefreshToken == "" {
		return false // a new token does not help
	}
	a.logger.Info("Garmin refused the token before it expired; getting a new one")
	a.ExpiresAt = float64(time.Now().Unix())
	return true
}

// rejectInterval is the least time between two refreshes for refused tokens.
const rejectInterval = 5 * time.Minute

// AccessTokenFactory returns the current access token, refreshing if needed.
// Used by the SignalR client.
func (a *HermesAuth) AccessTokenFactory(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.TokenExpired() {
		if err := a.refreshHermesTokenLocked(ctx); err != nil {
			return "", err
		}
	} else if a.unsaved && time.Since(a.saveTried) > time.Minute {
		unlock := lockSession(a.credsPath())
		a.saveRefreshed()
		unlock()
	}
	return a.AccessToken, nil
}

// credentials is the saved session.
type credentials struct {
	AccessToken  string  `json:"access_token"`
	RefreshToken string  `json:"refresh_token"`
	InstanceID   string  `json:"instance_id"`
	ExpiresAt    float64 `json:"expires_at"`
}

func readCredentials(path string) (credentials, error) {
	var c credentials
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("parsing credentials: %w", err)
	}
	return c, nil
}

// sessionLocks has a lock per credentials file: the relay, the one it
// replaces and the admin page each have their own HermesAuth.
var sessionLocks sync.Map

func lockSession(path string) (unlock func()) {
	if path == "" {
		return func() {}
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	l, _ := sessionLocks.LoadOrStore(path, new(sync.Mutex))
	mu := l.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (a *HermesAuth) useCredentials(c credentials) {
	a.AccessToken, a.RefreshToken, a.InstanceID, a.ExpiresAt = c.AccessToken, c.RefreshToken, c.InstanceID, c.ExpiresAt
}

// saveCredentials writes the tokens to disk, so that a crash leaves either the
// old file or the new one.
func (a *HermesAuth) saveCredentials() error {
	path := a.credsPath()
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(credentials{a.AccessToken, a.RefreshToken, a.InstanceID, a.ExpiresAt}, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".hermes_credentials-*") // only for the owner
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // gone already when all went well
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return err
	}
	a.unsaved = false
	a.logger.Debug("Saved credentials", "path", path)
	return nil
}

// setCredentials keeps the access/refresh tokens in memory only.
func (a *HermesAuth) setCredentials(instanceID string, tokens *AccessAndRefreshToken) {
	now := time.Now()
	a.AccessToken = tokens.AccessToken
	a.RefreshToken = tokens.RefreshToken
	a.InstanceID = instanceID
	a.refreshedAt = now
	a.ExpiresAt = float64(now.Unix()) + float64(tokens.ExpiresIn)
	if tokens.ExpiresIn <= 0 { // else every request would refresh
		a.ExpiresAt = float64(now.Add(10 * time.Minute).Unix())
	}
}

func (a *HermesAuth) credsPath() string {
	if a.SessionDir == "" {
		return ""
	}
	return filepath.Join(a.SessionDir, "hermes_credentials.json")
}

func (a *HermesAuth) doRequest(ctx context.Context, method, url string, headers http.Header, body []byte) (*http.Response, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	for k, v := range headers {
		req.Header[k] = v
	}

	a.logRequest(method, url, headers, body)

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, url, err)
	}

	// Read body for logging, then replace it so callers can still read it.
	respBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("%s %s: reading the response: %w", method, url, err)
	}
	a.logResponse(resp)
	a.logger.Log(context.TODO(), LevelTrace, "  Response body", "length", len(respBody), "json", truncate(string(respBody), 2000))
	resp.Body = io.NopCloser(bytes.NewReader(respBody))

	return resp, nil
}

func (a *HermesAuth) logRequest(method, url string, headers http.Header, body []byte) {
	a.logger.Log(context.TODO(), LevelTrace, ">>> "+method, "url", url)
	for k, v := range headers {
		val := strings.Join(v, ", ")
		if len(val) > 120 {
			a.logger.Log(context.TODO(), LevelTrace, "  Request header", "key", k, "value", val[:60]+"..."+val[len(val)-20:])
		} else {
			a.logger.Log(context.TODO(), LevelTrace, "  Request header", "key", k, "value", val)
		}
	}
	if body != nil {
		a.logger.Log(context.TODO(), LevelTrace, "  Request body", "json", string(body))
	}
}

func (a *HermesAuth) logResponse(resp *http.Response) {
	a.logger.Log(context.TODO(), LevelTrace, "<<< Response", "status", resp.StatusCode, "url", resp.Request.URL.String())
	for k, v := range resp.Header {
		a.logger.Log(context.TODO(), LevelTrace, "  Response header", "key", k, "value", strings.Join(v, ", "))
	}
}

func checkResponse(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(resp.Body)
	return &APIError{
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		Body:       string(body),
		URL:        resp.Request.URL.String(),
		Method:     resp.Request.Method,
	}
}
