package relay

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeIdP is an OpenID Connect provider that signs in claims at once.
type fakeIdP struct {
	*httptest.Server
	claims    map[string]any // extra ID token claims; may override the usual ones
	userinfo  map[string]any
	challenge string
	nonce     string
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keys := &oidctest.Server{PublicKeys: []oidctest.PublicKey{{PublicKey: key.Public(), KeyID: "k", Algorithm: oidc.RS256}}}
	idp := &fakeIdP{}
	mux := http.NewServeMux()
	mux.Handle("/", keys)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{
			"issuer": idp.URL, "authorization_endpoint": idp.URL + "/auth", "token_endpoint": idp.URL + "/token",
			"userinfo_endpoint": idp.URL + "/userinfo", "jwks_uri": idp.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		idp.challenge, idp.nonce = q.Get("code_challenge"), q.Get("nonce")
		http.Redirect(w, r, q.Get("redirect_uri")+"?code=the-code&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if r.FormValue("code") != "the-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != idp.challenge {
			http.Error(w, "bad code or verifier", http.StatusBadRequest)
			return
		}
		claims := map[string]any{"iss": idp.URL, "aud": "relay", "sub": "User-1", "nonce": idp.nonce,
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
		for k, v := range idp.claims {
			claims[k] = v
		}
		raw, _ := json.Marshal(claims)
		writeJSON(w, 200, map[string]any{"access_token": "at", "token_type": "Bearer",
			"id_token": oidctest.SignIDToken(key, "k", oidc.RS256, string(raw))})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, idp.userinfo) })
	idp.Server = httptest.NewServer(mux)
	t.Cleanup(idp.Close)
	return idp
}

// oidcAdmin serves an admin page that signs in at idp, and a browser for it.
func oidcAdmin(t *testing.T, idp *fakeIdP, allowed ...string) (*httptest.Server, *http.Client) {
	t.Helper()
	page := httptest.NewUnstartedServer(nil)
	base := "http://" + page.Listener.Addr().String()
	a := NewAdmin(writeExampleConfig(t, "http://openwa:2785"), AdminConfig{
		Password: "ignored-password",
		OIDC: OIDCConfig{Issuer: idp.URL, ClientID: "relay", ClientSecret: "s",
			RedirectURL: base + oidcCallbackPath, AllowedUsers: allowed},
	}, "test", nil, discardLog())
	page.Config.Handler = a.Handler()
	page.Start()
	t.Cleanup(page.Close)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	return page, &http.Client{Jar: jar}
}

func get(t *testing.T, c *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := c.Get(url)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

func TestOIDCSignInAndOut(t *testing.T) {
	idp := newFakeIdP(t)
	idp.claims = map[string]any{"email": "Me@example.com", "email_verified": true}
	page, c := oidcAdmin(t, idp, "me@example.com")

	code, _ := get(t, c, page.URL+"/api/status")
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _ = get(t, c, page.URL+"/app.js")
	assert.Equal(t, http.StatusUnauthorized, code)
	req, _ := http.NewRequest(http.MethodGet, page.URL+"/api/status", nil)
	req.SetBasicAuth("admin", "ignored-password")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "the password no longer counts")

	code, body := get(t, c, page.URL+"/")
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "Restart relay", "signed in and back on the page")
	code, body = get(t, c, page.URL+"/api/status")
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, `"user":"Me@example.com"`)

	req, _ = http.NewRequest(http.MethodPost, page.URL+"/api/logout", nil)
	resp, err = c.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "cross-site writes stay blocked")

	u, _ := url.Parse(page.URL)
	old := c.Jar.Cookies(u)
	require.NotEmpty(t, old)
	req.Header.Set("X-Relay-Admin", "1")
	resp, err = c.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	c.Jar.SetCookies(u, old)
	code, _ = get(t, c, page.URL+"/api/status")
	assert.Equal(t, http.StatusUnauthorized, code, "the session is gone on the server too")
}

func TestOIDCWhoMayUseThePage(t *testing.T) {
	for name, tc := range map[string]struct {
		claims, userinfo map[string]any
		allowed          []string
		want             int
	}{
		"someone else":            {map[string]any{"email": "x@example.com", "email_verified": true}, nil, []string{"me@example.com"}, 403},
		"unverified email":        {map[string]any{"email": "me@example.com", "email_verified": false}, nil, []string{"me@example.com"}, 403},
		"verification unknown":    {map[string]any{"email": "me@example.com"}, nil, []string{"me@example.com"}, 403},
		"verified as a string":    {map[string]any{"email": "me@example.com", "email_verified": "true"}, nil, []string{"me@example.com"}, 200},
		"user ID":                 {map[string]any{"email": "me@example.com"}, nil, []string{"User-1"}, 200},
		"user ID is exact":        {nil, nil, []string{"user-1"}, 403},
		"everyone":                {nil, nil, []string{"*"}, 200},
		"email from userinfo":     {nil, map[string]any{"sub": "User-1", "email": "me@example.com", "email_verified": true}, []string{"me@example.com"}, 200},
		"userinfo of another sub": {nil, map[string]any{"sub": "User-2", "email": "me@example.com", "email_verified": true}, []string{"me@example.com"}, 403},
		"another client's token":  {map[string]any{"aud": "other"}, nil, []string{"*"}, 502},
		"replayed token":          {map[string]any{"nonce": "old"}, nil, []string{"*"}, 502},
		"expired token":           {map[string]any{"exp": 1}, nil, []string{"*"}, 502},
	} {
		t.Run(name, func(t *testing.T) {
			idp := newFakeIdP(t)
			idp.claims, idp.userinfo = tc.claims, tc.userinfo
			page, c := oidcAdmin(t, idp, tc.allowed...)
			code, body := get(t, c, page.URL+"/")
			assert.Equal(t, tc.want, code, body)
			code, _ = get(t, c, page.URL+"/api/logs")
			assert.Equal(t, tc.want == 200, code == 200)
		})
	}
}

func TestOIDCCallbackNeedsItsOwnLogin(t *testing.T) {
	page, c := oidcAdmin(t, newFakeIdP(t), "*")
	for _, q := range []string{"", "?code=the-code", "?code=the-code&state=forged"} {
		code, body := get(t, c, page.URL+oidcCallbackPath+q)
		assert.Equal(t, http.StatusBadRequest, code)
		assert.Contains(t, body, "started elsewhere")
	}
}

func TestOIDCProviderDown(t *testing.T) {
	idp := newFakeIdP(t)
	page, c := oidcAdmin(t, idp, "*")
	idp.Close()
	code, body := get(t, c, page.URL+"/")
	assert.Equal(t, http.StatusBadGateway, code)
	assert.Contains(t, body, "cannot be reached")
}

func TestOIDCCookieFlags(t *testing.T) {
	o := newOIDCAuth(OIDCConfig{RedirectURL: "https://relay.example.com/oidc/callback"}, discardLog())
	rec := httptest.NewRecorder()
	o.setCookie(rec, oidcSessionCookie, "x", "/", time.Hour)
	ck := rec.Result().Cookies()[0]
	assert.True(t, ck.Secure && ck.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, ck.SameSite)

	o.sessions["old"] = oidcSession{user: "me", expires: time.Now().Add(-time.Second)}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: oidcSessionCookie, Value: "old"})
	assert.Empty(t, o.user(r), "sessions expire")
}

func TestOIDCConfigCheck(t *testing.T) {
	good := AdminConfig{Listen: ":8091", OIDC: OIDCConfig{Issuer: "https://auth.example.com", ClientID: "relay",
		RedirectURL: "https://relay.example.com/oidc/callback", AllowedUsers: []string{"me@example.com"}}}
	require.NoError(t, good.Check(), "no password needed")
	assert.True(t, good.authenticated())
	for want, f := range map[string]func(*AdminConfig){
		"issuer":        func(a *AdminConfig) { a.OIDC.Issuer = "auth.example.com" },
		"client_id":     func(a *AdminConfig) { a.OIDC.ClientID = "" },
		"redirect_url":  func(a *AdminConfig) { a.OIDC.RedirectURL = "https://relay.example.com/" },
		"allowed_users": func(a *AdminConfig) { a.OIDC.AllowedUsers = nil },
		"disable_auth":  func(a *AdminConfig) { a.DisableAuth = true },
	} {
		bad := good
		f(&bad)
		assert.ErrorContains(t, bad.Check(), want)
	}
}
