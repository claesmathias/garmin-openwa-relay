package garminmessenger

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// TokenPhone returns the phone number of the account an access token was
// issued to, or "" when the token does not say. Hermes tokens are JWTs whose
// "sub" claim (and hermes_auth.SMSNumber) is the account's E.164 number. The
// signature is not checked: this only reads our own saved token.
func TokenPhone(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Sub        string `json:"sub"`
		HermesAuth struct {
			SMSNumber string `json:"SMSNumber"`
		} `json:"hermes_auth"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	for _, p := range []string{claims.HermesAuth.SMSNumber, claims.Sub} {
		if p = strings.TrimSpace(p); strings.HasPrefix(p, "+") && len(p) > 4 {
			return p
		}
	}
	return ""
}

// Phone returns the phone number of the logged-in account, or "" if unknown.
func (a *HermesAuth) Phone() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return TokenPhone(a.AccessToken)
}

// SessionInfo describes the session for logs: the account's phone number (""
// if unknown), this device's registration ID and when the access token
// expires (zero if unknown).
func (a *HermesAuth) SessionInfo() (phone, instanceID string, expires time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ExpiresAt > 0 {
		expires = time.Unix(int64(a.ExpiresAt), 0).UTC()
	}
	return TokenPhone(a.AccessToken), a.InstanceID, expires
}

// SessionPhone returns the phone number of the account saved in dir, or ""
// when there is no session or it does not say.
func SessionPhone(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "hermes_credentials.json"))
	if err != nil {
		return ""
	}
	var creds struct {
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(data, &creds) != nil {
		return ""
	}
	return TokenPhone(creds.AccessToken)
}

// SamePhone reports whether two phone numbers have the same digits.
func SamePhone(a, b string) bool {
	digits := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, s)
	}
	return digits(a) != "" && digits(a) == digits(b)
}
