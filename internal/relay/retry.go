package relay

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"time"

	gm "garmin-openwa-relay/internal/hermes"
)

// Transient reports whether err is a failure that may pass on its own, so a
// relay that stopped with it is worth starting again without anyone fixing
// anything: OpenWA or Garmin unreachable (DNS, refused or reset connections,
// timeouts) or answering with a server error or "too many requests". Config
// mistakes, a rejected API key, an expired Garmin login or a certificate the
// relay does not trust are not: they need someone to act.
func Transient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gm.ErrConnectionLost) {
		return true // starting again tells what is wrong, if anything
	}
	var owErr *OpenWAError
	if errors.As(err, &owErr) {
		return transientStatus(owErr.Status)
	}
	var apiErr *gm.APIError
	if errors.As(err, &apiErr) {
		return transientStatus(apiErr.StatusCode)
	}
	// A certificate problem stays until someone fixes it, though it comes
	// wrapped in a *url.Error, which counts as a net.Error.
	var (
		unknownAuth  x509.UnknownAuthorityError
		hostErr      x509.HostnameError
		certInvalid  x509.CertificateInvalidError
		verifyErr    *tls.CertificateVerificationError
		recordHeader tls.RecordHeaderError
	)
	if errors.As(err, &unknownAuth) || errors.As(err, &hostErr) || errors.As(err, &certInvalid) ||
		errors.As(err, &verifyErr) || errors.As(err, &recordHeader) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH)
}

func transientStatus(code int) bool {
	return code >= 500 || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout
}

// RetryDelay is how long to wait before start attempt n+1 after n failed
// ones in a row (n from 0): 5s, doubling, at most 5 minutes.
func RetryDelay(n int) time.Duration {
	const first, most = 5 * time.Second, 5 * time.Minute
	d := first
	for i := 0; i < n && d < most; i++ {
		d *= 2
	}
	return min(d, most)
}
