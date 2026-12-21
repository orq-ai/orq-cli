package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const jwtFormatBody = `{"code":"authentication_required","message":"Authorization token format is invalid. Expected a valid JWT token.","request_id":"r9","doc_url":"https://docs.orq.ai/errors/authentication_required"}`

func TestDescribeAPIErrorNamesAnUnreadableCredential(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"401 JWT wording is replaced", http.StatusUnauthorized, jwtFormatBody, UnreadableCredentialSummary},
		{"the wording under error is replaced too", http.StatusUnauthorized, `{"error":"Expected a valid JWT token"}`, UnreadableCredentialSummary},
		{"the wording under an error object is replaced too", http.StatusUnauthorized, `{"error":{"message":"Expected a valid JWT token"}}`, UnreadableCredentialSummary},
		{"other 401s keep the API's message", http.StatusUnauthorized, `{"message":"Token invalid."}`, "Token invalid."},
		{"the same text on a 400 is left alone", http.StatusBadRequest, jwtFormatBody, "Authorization token format is invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DescribeAPIError(tc.status, []byte(tc.body))
			if !strings.HasPrefix(got, tc.want) {
				t.Fatalf("DescribeAPIError = %q, want prefix %q", got, tc.want)
			}
			if tc.want == UnreadableCredentialSummary && (strings.Contains(got, "JWT") || !strings.Contains(got, "docs: ")) {
				t.Fatalf("DescribeAPIError = %q, want the JWT wording gone and the docs line kept", got)
			}
			if IsUnreadableCredential(tc.status, []byte(tc.body)) != (tc.want == UnreadableCredentialSummary) {
				t.Fatalf("IsUnreadableCredential disagrees with DescribeAPIError for %q", tc.body)
			}
		})
	}
}

// The custom client renders errors itself, without commands.ExplainAPIError,
// so it must get the same wording.
func TestClientRequestNamesAnUnreadableCredential(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(jwtFormatBody))
	}))
	defer srv.Close()
	err := clientFor(srv).jsonRequest(http.MethodGet, srv.URL, "sk_fake", nil, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if !strings.HasPrefix(apiErr.Msg, UnreadableCredentialSummary) || strings.Contains(apiErr.Msg, "JWT") || !strings.Contains(apiErr.Msg, "request_id: r9") {
		t.Fatalf("Msg = %q", apiErr.Msg)
	}
}
