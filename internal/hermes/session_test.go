package garminmessenger

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rotatingServer accepts each refresh token once and only the newest access
// token, the strictest Garmin could be.
type rotatingServer struct {
	*httptest.Server
	t       *testing.T
	mu      sync.Mutex
	n       int
	refresh string // the only valid one
	access  string
	delay   time.Duration
	refused int // refreshes with a used token
	always  int // status for API calls, 0 = by token
	calls   int
}

func (s *rotatingServer) tokens() AppRegistrationResponse {
	s.n++
	s.access = fakeJWT(s.t, map[string]any{"sub": "+15550001111", "n": s.n})
	s.refresh = fmt.Sprintf("refresh-%d", s.n)
	return AppRegistrationResponse{InstanceID: testInstanceID, AccessAndRefreshToken: AccessAndRefreshToken{
		AccessToken: s.access, RefreshToken: s.refresh, ExpiresIn: 3600,
	}}
}

func newRotatingServer(t *testing.T) *rotatingServer {
	s := &rotatingServer{t: t}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		if r.URL.Path != "/Registration/App/Refresh" {
			defer s.mu.Unlock()
			s.calls++
			switch {
			case s.always != 0:
				w.WriteHeader(s.always)
			case r.Header.Get("Authorization") != "Bearer "+s.access:
				w.WriteHeader(http.StatusUnauthorized)
			default:
				_, _ = w.Write([]byte("{}"))
			}
			return
		}
		var body RefreshAuthBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.RefreshToken != s.refresh {
			s.refused++
			s.mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		res := s.tokens()
		s.mu.Unlock()
		time.Sleep(s.delay)
		_ = json.NewEncoder(w).Encode(res)
	}))
	t.Cleanup(s.Close)
	return s
}

// login saves a session in dir as a login does, expired if asked.
func (s *rotatingServer) login(dir string, expired bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := NewHermesAuth(WithSessionDir(dir))
	reg := s.tokens()
	a.setCredentials(reg.InstanceID, &reg.AccessAndRefreshToken)
	if expired {
		a.ExpiresAt = float64(time.Now().Add(-time.Hour).Unix())
	}
	require.NoError(s.t, a.saveCredentials())
}

func (s *rotatingServer) auth(dir string) *HermesAuth {
	return NewHermesAuth(WithHermesBase(s.URL), WithSessionDir(dir), WithLogger(discardLogger()))
}

func expire(a *HermesAuth) { a.ExpiresAt = float64(time.Now().Add(-time.Minute).Unix()) }

// A refresh whose caller gave up (a restart, a closed page) keeps the tokens.
func TestRefreshSurvivesACancelledCaller(t *testing.T) {
	s, dir := newRotatingServer(t), t.TempDir()
	s.login(dir, true)
	s.delay = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.NoError(t, s.auth(dir).Resume(ctx))
	b := s.auth(dir)
	require.NoError(t, b.Resume(context.Background()))
	assert.Equal(t, "refresh-2", b.RefreshToken)
	assert.ErrorIs(t, b.RefreshHermesToken(ctx), context.DeadlineExceeded, "nothing is sent once the caller is gone")
	assert.Zero(t, s.refused)
}

// Several users of one session do not use up each other's refresh token.
func TestSessionIsSharedSafely(t *testing.T) {
	s, dir := newRotatingServer(t), t.TempDir()
	s.login(dir, true)
	s.delay = 20 * time.Millisecond
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			a := s.auth(dir)
			assert.NoError(t, a.Resume(context.Background()))
			_, err := NewHermesAPI(a).GetConversations(context.Background())
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	assert.Zero(t, s.refused)
	assert.Equal(t, 2, s.n, "one login and one refresh")

	// The relay runs while the check command refreshes, twice.
	relay := s.auth(dir)
	require.NoError(t, relay.Resume(context.Background()))
	for range 2 {
		other := s.auth(dir)
		require.NoError(t, other.Resume(context.Background()))
		expire(other)
		require.NoError(t, other.RefreshHermesToken(context.Background()))
	}
	expire(relay)
	_, err := NewHermesAPI(relay).GetConversations(context.Background())
	require.NoError(t, err)
	assert.Zero(t, s.refused)
	assert.Equal(t, 4, s.n, "the relay uses what is saved")
}

// A login for the same account is not overwritten by the relay that is still
// running on the old one.
func TestRefreshKeepsNewerLoginForTheSameAccount(t *testing.T) {
	s, dir := newRotatingServer(t), t.TempDir()
	s.login(dir, false)
	a := s.auth(dir)
	require.NoError(t, a.Resume(context.Background()))

	newer, err := readCredentials(a.credsPath())
	require.NoError(t, err)
	newer.AccessToken = fakeJWT(t, map[string]any{"sub": "+15550001111", "new": true})
	newer.RefreshToken, newer.InstanceID = "new", "new-instance"
	b := s.auth(dir)
	b.useCredentials(newer)
	require.NoError(t, b.saveCredentials())

	expire(a)
	tok, err := a.AccessTokenFactory(context.Background())
	require.NoError(t, err)
	assert.Equal(t, newer.AccessToken, tok)
	saved, _ := readCredentials(a.credsPath())
	assert.Equal(t, "new-instance", saved.InstanceID)
}

func TestRefusedTokenIsReplacedOnce(t *testing.T) {
	s, dir := newRotatingServer(t), t.TempDir()
	s.login(dir, false)
	a := s.auth(dir)
	require.NoError(t, a.Resume(context.Background()))
	s.access = "revoked"
	api := NewHermesAPI(a)
	_, err := api.GetConversations(context.Background())
	require.NoError(t, err, "a refused token is replaced and the request repeated")
	assert.Equal(t, 2, s.n)

	s.always = http.StatusUnauthorized
	s.calls = 0
	for range 3 {
		_, err = api.GetConversations(context.Background())
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, 401, apiErr.StatusCode)
	}
	assert.Equal(t, 3, s.calls)
	assert.Equal(t, 2, s.n, "a new token does not help: no refresh for every request")
}

func TestIncompleteRefreshAnswers(t *testing.T) {
	answer := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) }))
	defer srv.Close()
	a := NewHermesAuth(WithHermesBase(srv.URL), WithSessionDir(t.TempDir()), WithLogger(discardLogger()))
	a.AccessToken, a.RefreshToken, a.InstanceID = "a", "r", "i"
	answer = `{}`
	require.Error(t, a.RefreshHermesToken(context.Background()))
	assert.Equal(t, "a", a.AccessToken)
	answer = `{"accessAndRefreshToken": {"accessToken": "b"}}`
	require.NoError(t, a.RefreshHermesToken(context.Background()))
	assert.Equal(t, []string{"b", "r", "i"}, []string{a.AccessToken, a.RefreshToken, a.InstanceID})
	assert.False(t, a.TokenExpired())
}

func TestUnsavedTokensAreSavedLater(t *testing.T) {
	s, dir := newRotatingServer(t), t.TempDir()
	s.login(dir, true)
	a := s.auth(dir)
	require.NoError(t, a.Resume(context.Background()))
	// Saving fails: a directory is in the way.
	require.NoError(t, os.Remove(a.credsPath()))
	require.NoError(t, os.MkdirAll(filepath.Join(a.credsPath(), "x"), 0o700))
	expire(a)
	require.NoError(t, a.RefreshHermesToken(context.Background()), "it goes on with the tokens in memory")
	assert.True(t, a.unsaved)
	require.NoError(t, os.RemoveAll(a.credsPath()))
	a.saveTried = time.Time{}
	_, err := a.AccessTokenFactory(context.Background())
	require.NoError(t, err)
	saved, err := readCredentials(a.credsPath())
	require.NoError(t, err)
	assert.Equal(t, a.RefreshToken, saved.RefreshToken)
	left, _ := filepath.Glob(filepath.Join(dir, ".hermes*"))
	assert.Empty(t, left)
	info, err := os.Stat(a.credsPath())
	require.NoError(t, err)
	assert.EqualValues(t, 0o600, info.Mode().Perm())
}

func TestLoginThatIsNotSavedFails(t *testing.T) {
	answer := `{"instanceId": "i", "accessAndRefreshToken": {"accessToken": "a", "refreshToken": "r", "expiresIn": 3600}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) }))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	a := NewHermesAuth(WithHermesBase(srv.URL), WithSessionDir(filepath.Join(file, "sub")), WithLogger(discardLogger()))
	assert.ErrorContains(t, a.ConfirmOTP(context.Background(), &OtpRequest{}, "1"), "could not be saved")
	answer = `{}`
	assert.Error(t, a.ConfirmOTP(context.Background(), &OtpRequest{}, "1"))
}

func TestMediaErrorsHideTheSignedAddress(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/Message") {
			_ = json.NewEncoder(w).Encode(map[string]string{"downloadUrl": srv.URL + "/f?X-Amz-Signature=secret"})
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	id := testMessageIDs(t).UUID
	_, err := NewHermesAPI(newTestAuth(srv.URL)).DownloadMedia(context.Background(), id, id, id, id, MediaTypeImageAvif)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")
	assert.NotContains(t, err.Error(), "secret")
}

func testMessageIDs(t *testing.T) MessageIDs {
	ids, err := NewMessageIDs()
	require.NoError(t, err)
	return ids
}
