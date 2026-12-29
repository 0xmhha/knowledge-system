package httpguard

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func basicCredentials(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

func TestBrowserTokenAuth(t *testing.T) {
	const token = "test-token"
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	cases := []struct {
		name    string
		token   string
		headers []string
		want    int
	}{
		{"auth off", "", nil, http.StatusOK},
		{"bearer", token, []string{"Bearer " + token}, http.StatusOK},
		{"basic", token, []string{basicCredentials("cks", token)}, http.StatusOK},
		{"basic with empty user name", token, []string{basicCredentials("", token)}, http.StatusOK},
		{"missing", token, nil, http.StatusUnauthorized},
		{"wrong bearer", token, []string{"Bearer wrong"}, http.StatusUnauthorized},
		{"wrong password", token, []string{basicCredentials("cks", "wrong")}, http.StatusUnauthorized},
		{"empty password", token, []string{basicCredentials("cks", "")}, http.StatusUnauthorized},
		{"token as user name", token, []string{basicCredentials(token, "")}, http.StatusUnauthorized},
		{"password pasted with the newline of the token file", token, []string{basicCredentials("cks", token+"\n")}, http.StatusOK},
		{"whitespace password", token, []string{basicCredentials("cks", " \n")}, http.StatusUnauthorized},
		{"whitespace inside the password", token, []string{basicCredentials("cks", "test- token")}, http.StatusUnauthorized},
		{"no colon", token, []string{"Basic " + base64.StdEncoding.EncodeToString([]byte(token))}, http.StatusUnauthorized},
		{"malformed base64", token, []string{"Basic !!!"}, http.StatusUnauthorized},
		{"700 KiB password", token, []string{basicCredentials("cks", strings.Repeat("a", 700<<10))}, http.StatusUnauthorized},
		{"two headers", token, []string{basicCredentials("cks", token), "Bearer " + token}, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for _, h := range tc.headers {
				req.Header.Add("Authorization", h)
			}
			rec := httptest.NewRecorder()
			BrowserTokenAuth(tc.token)(next).ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			var wantChallenges []string
			if tc.want == http.StatusUnauthorized {
				wantChallenges = []string{"Bearer", `Basic realm="cks viewer", charset="UTF-8"`}
			}
			if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, wantChallenges) {
				t.Fatalf("WWW-Authenticate = %q, want %q", got, wantChallenges)
			}
		})
	}
}

func TestSameOriginFetchOnly(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	cases := []struct {
		name  string
		sites []string
		want  int
	}{
		{"header absent", nil, http.StatusOK},
		{"same origin", []string{"same-origin"}, http.StatusOK},
		{"typed address", []string{"none"}, http.StatusOK},
		{"other port of this host", []string{"same-site"}, http.StatusForbidden},
		{"other site", []string{"cross-site"}, http.StatusForbidden},
		{"unknown value", []string{"future-value"}, http.StatusForbidden},
		{"conflicting values", []string{"same-origin", "cross-site"}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for _, site := range tc.sites {
				req.Header.Add("Sec-Fetch-Site", site)
			}
			rec := httptest.NewRecorder()
			SameOriginFetchOnly(next).ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}
