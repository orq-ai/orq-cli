package launch

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

type exportWriter func([]byte) (int, error)

func (w exportWriter) Write(b []byte) (int, error) { return w(b) }

type exportTransport func(*http.Request) (*http.Response, error)

func (f exportTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func exportResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
}

func TestClaudeExport(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	f, err := writer.Create("conversations.json")
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(f, "[]")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	const org = "12345678-1234-1234-1234-123456789abc"
	const endpoint = "/api/oauth/organizations/" + org + "/members/me/export_data"
	const id = "abcdefghijklmnop"
	var challenge string
	polls := 0
	e := claudeExport{client: &http.Client{Transport: exportTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" {
			t.Fatal("insecure request")
		}
		switch r.URL.Host {
		case "api.anthropic.com":
			var body map[string]string
			if r.Method != "POST" || r.URL.Path != "/v1/oauth/token" || json.NewDecoder(r.Body).Decode(&body) != nil || body["code"] != "test-code" || body["state"] == "" || body["client_id"] != "test-client" {
				t.Fatal("bad token request")
			}
			hash := sha256.Sum256([]byte(body["code_verifier"]))
			if base64.RawURLEncoding.EncodeToString(hash[:]) != challenge {
				t.Fatal("bad verifier")
			}
			return exportResponse(`{"access_token":"secret","scope":"user:data_export","account":{"email_address":"me@example.com"},"organization":{"uuid":"` + org + `"}}`), nil
		case "claude.ai":
			if r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("x-claudeai-expected-email") != "me@example.com" {
				t.Fatal("missing account binding")
			}
			switch r.Method + " " + r.URL.Path {
			case "POST " + endpoint:
				return exportResponse(`{"export_id":"` + id + `"}`), nil
			case "GET " + endpoint + "/" + id:
				polls++
				if polls == 1 {
					return exportResponse(`{"state":"pending"}`), nil
				}
				return exportResponse(`{"state":"ready"}`), nil
			case "POST " + endpoint + "/" + id + "/signed_url":
				return exportResponse(`{"signed_url":"https://storage.googleapis.com/manifest"}`), nil
			case "POST " + endpoint + "/part123456789012/signed_url":
				return exportResponse(`{"signed_url":"https://storage.googleapis.com/archive"}`), nil
			}
		case "storage.googleapis.com":
			if r.Method != "GET" || r.Header.Get("Authorization") != "" || r.Header.Get("x-claudeai-expected-email") != "" {
				t.Fatal("leaked credentials")
			}
			if r.URL.Path == "/manifest" {
				return exportResponse(`{"version":"1","data_files":[{"category":"conversations","export_url":"https://claude.ai/download/part123456789012"}]}`), nil
			}
			if r.URL.Path == "/archive" {
				return exportResponse(archive.String()), nil
			}
		}
		return nil, fmt.Errorf("unexpected request")
	})}}
	output := exportWriter(func(b []byte) (int, error) {
		_, link, ok := strings.Cut(string(b), "\nhttps://")
		if !ok {
			return len(b), nil
		}
		u, err := url.Parse("https://" + strings.TrimSpace(link))
		if err != nil || u.Host != "claude.ai" || u.Query().Get("scope") != exportScope {
			t.Fatal("invalid authorization URL")
		}
		q := u.Query()
		challenge = q.Get("code_challenge")
		for _, state := range []string{"wrong", q.Get("state")} {
			resp, err := http.Get(q.Get("redirect_uri") + "?code=test-code&state=" + state)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if (state == "wrong") != (resp.StatusCode == 400) {
				t.Fatal("wrong callback status")
			}
		}
		return len(b), nil
	})
	job, err := e.start(ctx, output, "test-client")
	if err != nil {
		t.Fatal(err)
	}
	paths, err := e.archives(ctx, job, t.TempDir())
	if err != nil || len(paths) != 1 || polls != 2 {
		t.Fatalf("download: %v, %d paths, %d polls", err, len(paths), polls)
	}
	info, err := os.Stat(paths[0])
	if err != nil || info.Size() != int64(archive.Len()) {
		t.Fatal("bad archive")
	}
}

func TestClaudeExportRejectsUnsafeDownloads(t *testing.T) {
	for _, target := range []string{"https://storage.googleapis.com.evil.example/export", "http://storage.googleapis.com/export", "https://user@storage.googleapis.com/export", "https://storage.googleapis.com/export?secret"} {
		e := claudeExport{client: &http.Client{Transport: exportTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "claude.ai" {
				return exportResponse(`{"signed_url":"` + target + `"}`), nil
			}
			if r.URL.String() != "https://storage.googleapis.com/export?secret" {
				t.Fatal("unsafe request")
			}
			return nil, fmt.Errorf("secret")
		})}}
		_, err := e.archives(t.Context(), "abcdefghijklmnop", t.TempDir())
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("unsafe result: %v", err)
		}
	}
}

func TestAutoExportFlags(t *testing.T) {
	agent := claudeAgent()
	opts := agent.ParseOptions()
	args := []string{"--import-desktop-history", "auto"}
	if _, _, err := ParseArgv(args, opts); err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{"--dry-run", "--import-desktop-history=other.zip"} {
		if _, _, err := ParseArgv(append(args, extra), opts); err == nil {
			t.Fatalf("accepted auto with %s", extra)
		}
	}
	t.Setenv("ORQ_CLAUDE_EXPORT_CLIENT_ID", "")
	err := importClaudeHistory(t.Context(), "claude", []string{"auto"}, false, io.Discard, &DesktopStore{})
	if err == nil || !strings.Contains(err.Error(), "ORQ_CLAUDE_EXPORT_CLIENT_ID") {
		t.Fatal("expected missing client error")
	}
}
