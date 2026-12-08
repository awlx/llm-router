package router

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

type authResult int

const (
	authAllowed authResult = iota
	authUnauthorized
	authForbidden
)

func isAdminPath(path string) bool {
	return path == "/metrics" || path == "/health" || path == "/ready"
}

// authenticate verifies client credentials, guest keys, exempt paths and trusted CIDRs.
func (r *Router) authenticate(request *http.Request) (principal, authResult) {
	if r.config.ClientAPIKey == "" && r.guests == nil {
		return principal{kind: principalOpen}, authAllowed
	}
	for _, path := range r.config.AuthExemptPaths {
		if request.URL.Path == path {
			return principal{kind: principalOpen}, authAllowed
		}
	}
	token, hasBearer := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if hasBearer && token != "" {
		if r.config.ClientAPIKey != "" && subtle.ConstantTimeCompare([]byte(token), []byte(r.config.ClientAPIKey)) == 1 {
			return principal{kind: principalAdmin}, authAllowed
		}
		if r.guests != nil {
			entry, matchedDisabled := r.guests.authenticate(token)
			if entry != nil {
				if isAdminPath(request.URL.Path) {
					return principal{kind: principalGuest, guest: entry}, authForbidden
				}
				return principal{kind: principalGuest, guest: entry}, authAllowed
			}
			if matchedDisabled {
				return principal{}, authUnauthorized
			}
		}
	}
	if len(r.authTrustedCIDRs) > 0 {
		if ip := clientIPForAuth(request, r.trustedProxies); ip != nil && isTrusted(ip, r.authTrustedCIDRs) {
			return principal{kind: principalTrusted}, authAllowed
		}
	}
	return principal{}, authUnauthorized
}
