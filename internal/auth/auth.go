package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
)

func Bearer(token string, next http.Handler) http.Handler {
	expected := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, credentials, found := strings.Cut(r.Header.Get("Authorization"), " ")
		presented := sha256.Sum256([]byte(credentials))
		if !found || !strings.EqualFold(scheme, "Bearer") || credentials == "" || subtle.ConstantTimeCompare(expected[:], presented[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("{\"error\":{\"message\":\"valid bearer credentials are required\",\"type\":\"unauthorized\",\"code\":\"unauthorized\"}}\n"))
			return
		}
		next.ServeHTTP(w, r)
	})
}
