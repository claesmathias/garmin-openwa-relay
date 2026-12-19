package garminmessenger

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeJWT builds an unsigned token carrying the given claims.
func fakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	require.NoError(t, err)
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc(b) + ".sig"
}

func TestTokenPhone(t *testing.T) {
	assert.Equal(t, "+15550001111", TokenPhone(fakeJWT(t, map[string]any{
		"sub": "+15550002222", "hermes_auth": map[string]any{"SMSNumber": "+15550001111"},
	})), "SMSNumber wins")
	assert.Equal(t, "+15550002222", TokenPhone(fakeJWT(t, map[string]any{"sub": "+15550002222"})))
	assert.Empty(t, TokenPhone(fakeJWT(t, map[string]any{"sub": "user-123"})), "not a phone")
	assert.Empty(t, TokenPhone("opaque-token"))
	assert.Empty(t, TokenPhone("a.!!!.c"), "bad base64")
	assert.Empty(t, TokenPhone("a."+base64.RawURLEncoding.EncodeToString([]byte("nope"))+".c"), "bad JSON")

	a := NewHermesAuth()
	a.AccessToken = fakeJWT(t, map[string]any{"sub": "+15550002222"})
	assert.Equal(t, "+15550002222", a.Phone())
}

func TestSessionPhone(t *testing.T) {
	dir := t.TempDir()
	assert.Empty(t, SessionPhone(dir), "no session")
	path := filepath.Join(dir, "hermes_credentials.json")
	require.NoError(t, os.WriteFile(path, []byte("{bad"), 0o600))
	assert.Empty(t, SessionPhone(dir), "bad file")
	tok := fakeJWT(t, map[string]any{"sub": "+15550002222"})
	require.NoError(t, os.WriteFile(path, []byte(`{"access_token":"`+tok+`"}`), 0o600))
	assert.Equal(t, "+15550002222", SessionPhone(dir))
}

func TestSamePhone(t *testing.T) {
	assert.True(t, SamePhone("+1 555-000 1111", "15550001111"))
	assert.False(t, SamePhone("+15550001111", "+15550002222"))
	assert.False(t, SamePhone("", ""), "empty numbers never match")
}

// A refresh by the old relay must not overwrite a login for another account
// that the admin page saved in the meantime.
func TestRefreshKeepsNewerLoginForAnotherAccount(t *testing.T) {
	oldTok := fakeJWT(t, map[string]any{"sub": "+15550001111", "n": 2})
	newLogin := fakeJWT(t, map[string]any{"sub": "+15550002222"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(AppRegistrationResponse{
			InstanceID:            testInstanceID,
			AccessAndRefreshToken: AccessAndRefreshToken{AccessToken: oldTok, RefreshToken: "r2", ExpiresIn: 3600},
		})
	}))
	defer server.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "hermes_credentials.json")
	saved := []byte(`{"access_token":"` + newLogin + `"}`)
	require.NoError(t, os.WriteFile(path, saved, 0o600))

	a := NewHermesAuth(WithHermesBase(server.URL), WithSessionDir(dir))
	a.RefreshToken = "r1"
	a.InstanceID = testInstanceID
	require.NoError(t, a.RefreshHermesToken(context.Background()))
	assert.Equal(t, oldTok, a.AccessToken, "refreshed token kept in memory")
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, saved, got, "the newer login is untouched")

	// The same account is saved as usual.
	require.NoError(t, os.WriteFile(path, []byte(`{"access_token":"`+fakeJWT(t, map[string]any{"sub": "+15550001111"})+`"}`), 0o600))
	require.NoError(t, a.RefreshHermesToken(context.Background()))
	assert.Equal(t, "+15550001111", SessionPhone(dir))
	got, _ = os.ReadFile(path)
	assert.Contains(t, string(got), oldTok)
}

func TestSessionInfo(t *testing.T) {
	a := NewHermesAuth()
	phone, id, exp := a.SessionInfo()
	assert.Empty(t, phone)
	assert.Empty(t, id)
	assert.True(t, exp.IsZero())

	a.AccessToken = fakeJWT(t, map[string]any{"sub": "+15550002222"})
	a.InstanceID = "instance-123"
	a.ExpiresAt = 1800000000
	phone, id, exp = a.SessionInfo()
	assert.Equal(t, "+15550002222", phone)
	assert.Equal(t, "instance-123", id)
	assert.Equal(t, int64(1800000000), exp.Unix())
}
