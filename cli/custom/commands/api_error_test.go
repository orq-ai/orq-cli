package commands

import (
	"errors"
	"strings"
	"testing"
)

func TestExplainAPIError(t *testing.T) {
	longBody := strings.Repeat("proxy failure ", 80)
	cases := []struct {
		name, in string
		want     []string
		absent   []string
		apiKey   bool
	}{
		{
			name:   "message and doc link replace the raw body, with a fix",
			in:     "error calling operation: HTTP 401:\n" + `{"code":"authentication_required","message":"Token invalid.","request_id":"r1","doc_url":"https://docs.orq.ai/errors/x","details":{}}`,
			want:   []string{"HTTP 401 Unauthorized: Token invalid.", "docs: https://docs.orq.ai/errors/x", "request_id: r1", "orq auth login"},
			absent: []string{"error calling operation", `"code"`},
		},
		{
			name:   "an unreadable API key is called invalid, not a JWT problem",
			apiKey: true,
			in:     "error calling operation: HTTP 401:\n" + `{"code":"authentication_required","message":"Authorization token format is invalid. Expected a valid JWT token.","request_id":"r2","doc_url":"https://docs.orq.ai/errors/authentication_required"}`,
			want:   []string{"HTTP 401 Unauthorized: the credential is not valid", "request_id: r2", "docs: https://docs.orq.ai/errors/authentication_required", "could not read the API key", "Copy the whole key again"},
			absent: []string{"JWT", "credential was rejected", "orq auth login"},
		},
		{
			name:   "the same 401 under a session does not blame an API key",
			in:     "error calling operation: HTTP 401:\n" + `{"message":"Authorization token format is invalid. Expected a valid JWT token."}`,
			want:   []string{"HTTP 401 Unauthorized: the credential is not valid", "orq auth login"},
			absent: []string{"JWT", "API key", "Copy the whole key"},
		},
		{
			name:   "project scope 403 says the key is the limit",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"code":7,"message":"Project out of scope for this API key.","details":[]}`,
			want:   []string{"HTTP 403 Forbidden: Project out of scope", "docs: https://docs.orq.ai/reference", "limited to other projects", "orq doctor"},
			absent: []string{"orq status"},
		},
		{
			name:   "the same 403 under a session does not blame an API key",
			in:     "error calling operation: HTTP 403:\n" + `{"code":7,"message":"Project out of scope for this API key.","details":[]}`,
			want:   []string{"no access to this"},
			absent: []string{"limited to other projects"},
		},
		{
			name:   "a not-authorized 403 names the credential, where it is set and next steps",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"message":"You are not authorized to access this resource."}`,
			want:   []string{"You are not authorized to access this resource.", "Credential sent: ORQ_API_KEY", "Reaches:", "Next steps:", "orq doctor"},
		},
		{
			name:   "an insufficient_scope 403 points an API key at the named permission",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"code":"insufficient_scope","message":"Not authorized: missing permission api-key.list.","details":{"required":"api-key.list","scope":"WORKSPACE"}}`,
			want:   []string{"missing permission api-key.list", "The API key lacks the permission this error names", "management key"},
			absent: []string{"Usual causes", "different workspace"},
		},
		{
			name:   "an insufficient_scope 403 without a required permission keeps the usual causes",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"code":"insufficient_scope","message":"Forbidden"}`,
			want:   []string{"Usual causes"},
			absent: []string{"The API key lacks the permission this error names"},
		},
		{
			name:   "an authz write reason counts as a named permission",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"code":7,"message":"not authorized for this endpoint (requires the dataset write permission)","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AUTHZ_NOT_AUTHORIZED_REQUIRES_WRITE_PERMISSION"}]}`,
			want:   []string{"requires the dataset write permission", "The API key lacks the permission this error names"},
			absent: []string{"Usual causes"},
		},
		{
			name:   "an authz read reason counts as a named permission",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"code":7,"message":"not authorized for this endpoint (requires the traces read permission)","details":[{"reason":"AUTHZ_NOT_AUTHORIZED_REQUIRES_READ_PERMISSION"}]}`,
			want:   []string{"The API key lacks the permission this error names"},
		},
		{
			name:   "a plain Missing permission body counts as a named permission",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"error":"Missing permission: model.create"}`,
			want:   []string{"Missing permission: model.create", "The API key lacks the permission this error names"},
			absent: []string{"Usual causes"},
		},
		{
			name:   "an OpenAI-style error object counts as a named permission",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"error":{"message":"Missing permission: batches.execute","type":"permission_error","code":"permission_denied"}}`,
			want:   []string{"Missing permission: batches.execute", "The API key lacks the permission this error names"},
			absent: []string{"Usual causes"},
		},
		{
			name:   "a Missing permission message field counts as a named permission",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"message":"Missing permission: api-key.list"}`,
			want:   []string{"Missing permission: api-key.list", "The API key lacks the permission this error names"},
			absent: []string{"Usual causes"},
		},
		{
			name:   "the lowercase common.missing_permission message counts by its reason",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"code":7,"message":"missing permission: workspace.delete","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"COMMON_MISSING_PERMISSION","domain":"orq.ai"}]}`,
			want:   []string{"missing permission: workspace.delete", "The API key lacks the permission this error names", "projects the key covers"},
			absent: []string{"Usual causes"},
		},
		{
			name:   "a missing-permission reason counts whatever language the message is in",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"code":7,"message":"Permissão ausente: skill.create","details":[{"reason":"MIDDLEWARE_MISSING_PERMISSION"}]}`,
			want:   []string{"The API key lacks the permission this error names"},
			absent: []string{"Usual causes"},
		},
		{
			name:   "a lowercase message without a reason counts too",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"message":"missing permission: workspace.delete"}`,
			want:   []string{"The API key lacks the permission this error names"},
			absent: []string{"Usual causes"},
		},
		{
			name:   "a login session is not told to change a key",
			in:     "error calling operation: HTTP 403:\n" + `{"error":"Missing permission: model.create"}`,
			want:   []string{"Your login lacks the permission this error names", "workspace admin", "access to the project"},
			absent: []string{"Add it to the key", "Usual causes"},
		},
		{
			name:   "a permission phrase inside an unrelated message keeps the generic guidance",
			apiKey: true,
			in:     "error calling operation: HTTP 403:\n" + `{"message":"Request blocked; contact support about the missing permission flag."}`,
			want:   []string{"Usual causes"},
			absent: []string{"lacks the permission this error names"},
		},
		{
			name: "validation details are kept whole",
			in:   "error calling operation: HTTP 400:\n" + `{"message":"Invalid body","details":{"issues":[{"path":["name"],"message":"Required"}]}}`,
			want: []string{"HTTP 400 Bad Request: Invalid body", "name: Required"},
		},
		{
			name: "details.reason is shown with its param",
			in:   "error calling operation: HTTP 400:\n" + `{"code":"invalid_request_body","details":{"reason":"owner.type must be service_account"},"message":"Request body failed validation.","param":"owner"}`,
			want: []string{"HTTP 400 Bad Request: Request body failed validation.", "owner: owner.type must be service_account"},
		},
		{
			name: "a non-JSON body passes through",
			in:   "error calling operation: HTTP 502:\nbad gateway",
			want: []string{"HTTP 502 Bad Gateway: request failed with status 502", "bad gateway", "docs: https://docs.orq.ai/reference", "failed on its side"},
		},
		{
			name:   "a long non-JSON body is bounded",
			in:     "error calling operation: HTTP 502:\n" + longBody,
			want:   []string{"HTTP 502 Bad Gateway: request failed with status 502", "…", "docs: https://docs.orq.ai/reference"},
			absent: []string{longBody},
		},
		{
			name: "404 keeps the status NotFoundScopeHint matches on",
			in:   "error calling operation: HTTP 404:\n" + `{"message":"trace not found"}`,
			want: []string{"HTTP 404 Not Found: trace not found"},
		},
		{
			name: "context a command wrapped around the status is kept",
			in:   "fetch trace t1: HTTP 404:\n" + `{"message":"trace not found"}`,
			want: []string{"fetch trace t1: HTTP 404 Not Found: trace not found"},
		},
		{
			name:   "context appended after a JSON body is kept outside the body",
			in:     "get trace t1: HTTP 404:\n" + `{"message":"trace not found"}` + "\n\nThe active project is p1; switch with `orq projects use <project>`.\n",
			want:   []string{"get trace t1: HTTP 404 Not Found: trace not found", "docs: https://docs.orq.ai/reference", "The active project is p1"},
			absent: []string{`{"message"`},
		},
		{
			name: "flat issues are shown",
			in:   "error calling operation: HTTP 400:\n" + `{"message":"Invalid body","issues":[{"path":["name"],"message":"Required"}]}`,
			want: []string{"name: Required"},
		},
		{
			name: "flat errors are shown",
			in:   "error calling operation: HTTP 400:\n" + `{"message":"Invalid body","errors":[{"path":["model"],"message":"Unknown"}]}`,
			want: []string{"model: Unknown"},
		},
		{
			name:   "unknown HTTP status has no empty reason-phrase space",
			in:     "error calling operation: HTTP 520:\n" + `{"message":"Proxy failed"}`,
			want:   []string{"HTTP 520: Proxy failed"},
			absent: []string{"HTTP 520 :"},
		},
		{
			name:   "the --profile variant of the stale remedy is replaced too",
			in:     "missing API key; configure a profile with `auth setup --profile dev` or set ORQ_API_KEY",
			want:   []string{"run `orq auth login` or set ORQ_API_KEY"},
			absent: []string{"auth setup"},
		},
		{
			name:   "the stale auth setup remedy names orq auth login",
			in:     "error calling operation: request failed: missing API key; configure a profile with `auth setup` or set ORQ_API_KEY",
			want:   []string{"run `orq auth login` or set ORQ_API_KEY"},
			absent: []string{"auth setup"},
		},
		{
			name:   "the binary-prefixed stale remedy is replaced too",
			in:     "missing API key; configure a profile with `orq auth setup --profile dev` or set ORQ_API_KEY",
			want:   []string{"run `orq auth login` or set ORQ_API_KEY"},
			absent: []string{"auth setup"},
		},
		{
			name: "the unreadable-store text passes through unchanged",
			in:   "profile dev key is in macOS Keychain, which could not be read; Running `orq auth setup --profile dev` would replace it",
			want: []string{"Running `orq auth setup --profile dev` would replace it"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ORQ_API_KEY", "sk-orq-01ARZ3NDEKTSV4RRFFQ69G5FAV-secret")
			prev := explicitAPIKey
			explicitAPIKey = tc.apiKey
			t.Cleanup(func() { explicitAPIKey = prev })
			orig := errors.New(tc.in)
			got := ExplainAPIError(orig)
			if !errors.Is(got, orig) {
				t.Errorf("rewritten error no longer wraps the original")
			}
			for _, w := range tc.want {
				if !strings.Contains(got.Error(), w) {
					t.Errorf("missing %q in:\n%s", w, got)
				}
			}
			for _, a := range tc.absent {
				if strings.Contains(got.Error(), a) {
					t.Errorf("unexpected %q in:\n%s", a, got)
				}
			}
		})
	}
	if ExplainAPIError(nil) != nil {
		t.Error("nil error was not passed through")
	}
	plain := errors.New("unknown profile")
	if ExplainAPIError(plain) != plain {
		t.Error("an unrelated error was rewritten")
	}
}
