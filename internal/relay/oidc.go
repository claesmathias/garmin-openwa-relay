package relay

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	oidcCallbackPath   = "/oidc/callback"
	oidcLoginPath      = "/oidc/login"
	oidcSignedOutPath  = "/oidc/signed-out"
	oidcSessionCookie  = "relay_session"
	oidcFlowCookie     = "relay_oidc"
	oidcSessionTTL     = 12 * time.Hour
	oidcFlowTTL        = 10 * time.Minute
	oidcAnyUser        = "*"
	oidcRequestTimeout = 15 * time.Second
)

// OIDCConfig signs users in to the admin page through an OpenID Connect
// provider (Authelia, Authentik, Keycloak, Google, ...).
type OIDCConfig struct {
	// Issuer is the provider's issuer URL, e.g. "https://auth.example.com".
	// Empty turns OpenID Connect off.
	Issuer string `yaml:"issuer"`
	// ClientID and ClientSecret are the client registered at the provider. The
	// secret can stay empty for a public client: logins always use PKCE.
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
	// RedirectURL is the page's own address followed by /oidc/callback, as
	// registered at the provider.
	RedirectURL string `yaml:"redirect_url"`
	// AllowedUsers lists who may sign in, by email address (which the provider
	// must report as verified) or by the provider's user ID (the "sub" claim).
	// "*" lets in everyone the provider lets use this client.
	AllowedUsers []string `yaml:"allowed_users"`
}

func (o OIDCConfig) enabled() bool { return o.Issuer != "" }

func (o *OIDCConfig) normalize() {
	o.Issuer = strings.TrimSpace(o.Issuer) // a trailing slash is part of the issuer
	o.ClientID = strings.TrimSpace(o.ClientID)
	o.RedirectURL = strings.TrimSpace(o.RedirectURL)
	users := o.AllowedUsers[:0:0]
	for _, u := range o.AllowedUsers {
		if u = strings.TrimSpace(u); u != "" {
			users = append(users, u)
		}
	}
	o.AllowedUsers = users
}

func (o OIDCConfig) check() error {
	if !o.enabled() {
		return nil
	}
	if u, err := url.Parse(o.Issuer); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("admin.oidc.issuer %q is not a URL, e.g. https://auth.example.com", o.Issuer)
	}
	if o.ClientID == "" {
		return errors.New("admin.oidc.client_id is required with admin.oidc.issuer")
	}
	if u, err := url.Parse(o.RedirectURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
		u.Path != oidcCallbackPath || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("admin.oidc.redirect_url %q must be the page's address followed by %s, e.g. https://relay.example.com%s", o.RedirectURL, oidcCallbackPath, oidcCallbackPath)
	}
	if len(o.AllowedUsers) == 0 {
		return errors.New(`admin.oidc.allowed_users is required with admin.oidc.issuer: list email addresses or user IDs, or "*" for everyone the provider lets in`)
	}
	return nil
}

// allows reports whether an account may use the page. An unverified email is
// not proof of anything: some providers let users type any address.
func (o OIDCConfig) allows(sub, email string, verified bool) bool {
	for _, u := range o.AllowedUsers {
		if u == oidcAnyUser || u == sub || verified && email != "" && strings.EqualFold(u, email) {
			return true
		}
	}
	return false
}

// oidcAuth signs users in and keeps their sessions, in memory: after a restart
// of the process everyone signs in again.
type oidcAuth struct {
	cfg    OIDCConfig
	log    *slog.Logger
	client *http.Client
	secure bool // cookies only go over https

	mu       sync.Mutex
	provider *oidc.Provider // nil until the provider first answered
	sessions map[string]oidcSession
}

type oidcSession struct {
	user    string
	expires time.Time
}

func newOIDCAuth(cfg OIDCConfig, log *slog.Logger) *oidcAuth {
	return &oidcAuth{
		cfg:      cfg,
		log:      log,
		client:   &http.Client{Timeout: oidcRequestTimeout},
		secure:   strings.HasPrefix(cfg.RedirectURL, "https://"),
		sessions: map[string]oidcSession{},
	}
}

// getProvider reads the provider's discovery document, once it answers: the
// provider may start after the relay.
func (o *oidcAuth) getProvider() (*oidc.Provider, error) {
	o.mu.Lock()
	p := o.provider
	o.mu.Unlock()
	if p != nil {
		return p, nil
	}
	// The provider keeps this context to fetch signing keys later on.
	p, err := oidc.NewProvider(oidc.ClientContext(context.Background(), o.client), o.cfg.Issuer)
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	o.provider = p
	o.mu.Unlock()
	return p, nil
}

func (o *oidcAuth) oauth(p *oidc.Provider) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     o.cfg.ClientID,
		ClientSecret: o.cfg.ClientSecret,
		Endpoint:     p.Endpoint(),
		RedirectURL:  o.cfg.RedirectURL,
		Scopes:       []string{oidc.ScopeOpenID, "email", "profile"},
	}
}

// user returns who is signed in on this request, or "".
func (o *oidcAuth) user(r *http.Request) string {
	c, err := r.Cookie(oidcSessionCookie)
	if err != nil {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	s, ok := o.sessions[c.Value]
	if !ok || time.Now().After(s.expires) {
		return ""
	}
	return s.user
}

func (o *oidcAuth) setCookie(w http.ResponseWriter, name, value, path string, ttl time.Duration) {
	c := &http.Cookie{
		Name: name, Value: value, Path: path, MaxAge: int(ttl.Seconds()),
		HttpOnly: true, Secure: o.secure,
		// Lax, not Strict: the provider sends the browser back from its own site.
		SameSite: http.SameSiteLaxMode,
	}
	if ttl <= 0 {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

// serve answers the sign-in routes, which need no session. It reports whether
// the request was one.
func (o *oidcAuth) serve(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch r.URL.Path {
	case oidcLoginPath:
		o.handleLogin(w, r)
	case oidcCallbackPath:
		o.handleCallback(w, r)
	case oidcSignedOutPath:
		oidcPage(w, http.StatusOK, "Signed out", "You are signed out of this page.")
	default:
		return false
	}
	return true
}

func (o *oidcAuth) handleLogin(w http.ResponseWriter, r *http.Request) {
	p, err := o.getProvider()
	if err != nil {
		o.log.Error("The OpenID Connect provider cannot be used", "issuer", o.cfg.Issuer, "error", err)
		oidcPage(w, http.StatusBadGateway, "Cannot sign in", "The sign-in provider cannot be reached or is not set up right. The relay's log has the details.")
		return
	}
	// The browser keeps the login's state, so requests from strangers use no
	// memory here, and a callback only counts in the browser that started it.
	state, nonce, verifier := rand.Text(), rand.Text(), oauth2.GenerateVerifier()
	o.setCookie(w, oidcFlowCookie, state+"."+nonce+"."+verifier, "/oidc/", oidcFlowTTL)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, o.oauth(p).AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)), http.StatusFound)
}

func (o *oidcAuth) handleCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	var flow []string
	if c, err := r.Cookie(oidcFlowCookie); err == nil {
		flow = strings.Split(c.Value, ".")
	}
	o.setCookie(w, oidcFlowCookie, "", "/oidc/", 0)
	if len(flow) != 3 || flow[0] == "" || subtle.ConstantTimeCompare([]byte(flow[0]), []byte(q.Get("state"))) != 1 {
		oidcPage(w, http.StatusBadRequest, "Cannot sign in", "This sign-in has expired or was started elsewhere. Open the page at "+strings.TrimSuffix(o.cfg.RedirectURL, oidcCallbackPath)+" and try again.")
		return
	}
	if e := q.Get("error"); e != "" {
		o.log.Warn("The OpenID Connect provider refused a sign-in", "error", e, "description", q.Get("error_description"))
		oidcPage(w, http.StatusForbidden, "Cannot sign in", "The sign-in provider refused: "+firstNonEmpty(q.Get("error_description"), e))
		return
	}
	sub, email, verified, err := o.identify(r.Context(), q.Get("code"), flow[1], flow[2])
	if err != nil {
		o.log.Error("OpenID Connect sign-in failed", "error", err)
		oidcPage(w, http.StatusBadGateway, "Cannot sign in", "The sign-in could not be checked. The relay's log has the details.")
		return
	}
	if !o.cfg.allows(sub, email, verified) {
		o.log.Warn("Admin page sign-in refused: not in admin.oidc.allowed_users", "email", email, "email_verified", verified, "user_id", sub)
		msg := fmt.Sprintf("This account may not use this page. Email: %s, user ID: %s.", firstNonEmpty(email, "none"), sub)
		if email != "" && !verified {
			msg += " The provider does not report the email address as verified, so only the user ID counts in admin.oidc.allowed_users."
		}
		oidcPage(w, http.StatusForbidden, "No access", msg)
		return
	}
	user, token, now := firstNonEmpty(email, sub), rand.Text(), time.Now()
	o.mu.Lock()
	for t, s := range o.sessions {
		if now.After(s.expires) {
			delete(o.sessions, t)
		}
	}
	o.sessions[token] = oidcSession{user: user, expires: now.Add(oidcSessionTTL)}
	o.mu.Unlock()
	o.setCookie(w, oidcSessionCookie, token, "/", oidcSessionTTL)
	o.log.Info("Signed in to the admin page", "user", user, "user_id", sub)
	http.Redirect(w, r, "/", http.StatusFound)
}

// identify trades the provider's code for the user's identity.
func (o *oidcAuth) identify(ctx context.Context, code, nonce, verifier string) (sub, email string, verified bool, err error) {
	p, err := o.getProvider()
	if err != nil {
		return "", "", false, err
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, o.client), 2*oidcRequestTimeout)
	defer cancel()
	tok, err := o.oauth(p).Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return "", "", false, fmt.Errorf("exchanging the code: %w", err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return "", "", false, errors.New("the provider sent no ID token")
	}
	idt, err := p.Verifier(&oidc.Config{ClientID: o.cfg.ClientID}).Verify(ctx, raw)
	if err != nil {
		return "", "", false, fmt.Errorf("checking the ID token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(nonce)) != 1 {
		return "", "", false, errors.New("checking the ID token: wrong nonce")
	}
	var claims struct {
		Email    string `json:"email"`
		Verified any    `json:"email_verified"` // some providers send a string
	}
	if err := idt.Claims(&claims); err != nil {
		return "", "", false, fmt.Errorf("reading the ID token: %w", err)
	}
	if claims.Email != "" {
		return idt.Subject, claims.Email, claims.Verified == true || claims.Verified == "true", nil
	}
	// Some providers (Authelia) only give the email address on request.
	info, err := p.UserInfo(ctx, oauth2.StaticTokenSource(tok))
	if err != nil || info.Subject != idt.Subject {
		o.log.Debug("No email address from the OpenID Connect provider", "error", err)
		return idt.Subject, "", false, nil // the user ID may still be allowed
	}
	return idt.Subject, info.Email, info.EmailVerified, nil
}

// signOut ends the request's session. The user stays signed in at the provider.
func (o *oidcAuth) signOut(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(oidcSessionCookie); err == nil {
		o.mu.Lock()
		delete(o.sessions, c.Value)
		o.mu.Unlock()
	}
	o.setCookie(w, oidcSessionCookie, "", "/", 0)
}

var oidcTmpl = template.Must(template.New("oidc").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} – Garmin ↔ WhatsApp Relay</title>
<link rel="stylesheet" href="/style.css">
</head>
<body>
<main>
  <article class="card narrow">
    <h2>{{.Title}}</h2>
    <p>{{.Text}}</p>
    <p><a href="` + oidcLoginPath + `">Sign in</a></p>
  </article>
</main>
</body>
</html>
`))

func oidcPage(w http.ResponseWriter, code int, title, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_ = oidcTmpl.Execute(w, struct{ Title, Text string }{title, text})
}

// signedInUser returns the OpenID Connect user of a request, or "".
func (a *Admin) signedInUser(r *http.Request) string {
	if a.oidc == nil {
		return ""
	}
	return a.oidc.user(r)
}

func (a *Admin) handleLogout(w http.ResponseWriter, r *http.Request) {
	if a.oidc == nil {
		writeErr(w, http.StatusConflict, "admin.oidc is not in use")
		return
	}
	a.log.Info("Signed out of the admin page", "user", a.oidc.user(r))
	a.oidc.signOut(w, r)
	writeJSON(w, http.StatusOK, map[string]string{"next": oidcSignedOutPath})
}
