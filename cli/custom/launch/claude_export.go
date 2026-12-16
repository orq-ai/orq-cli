package launch

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"time"

	"orq/cli/custom/auth"
)

const exportScope = "user:data_export"
const exportSizeLimit = 2 << 30

var exportID = regexp.MustCompile(`^[A-Za-z0-9_-]{16,256}$`)

type exportGrant struct {
	Token        string `json:"access_token"`
	Scope        string `json:"scope"`
	Organization struct {
		UUID string `json:"uuid"`
	} `json:"organization"`
	Account struct {
		Email string `json:"email_address"`
	} `json:"account"`
}

func authorizeExport(ctx context.Context, out io.Writer, clientID string) ([]byte, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer listener.Close()
	host := listener.Addr().String()
	redirect := "http://" + host + "/callback"
	state := rand.Text()
	verifier := rand.Text() + rand.Text()
	challenge := sha256.Sum256([]byte(verifier))
	query := url.Values{
		"client_id": {clientID}, "response_type": {"code"}, "scope": {exportScope},
		"state": {state}, "redirect_uri": {redirect}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	codes := make(chan string, 1)
	server := http.Server{ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 16384}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != "GET" || r.Host != host || r.URL.Path != "/callback" || q.Get("state") != state {
			http.Error(w, "Invalid callback", 400)
			return
		}
		code := q.Get("code")
		if q.Get("error") != "" {
			code = ""
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintln(w, "Return to the Orq CLI to check your export.")
		select {
		case codes <- code:
		default:
		}
	})
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
	defer func() {
		drain, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if server.Shutdown(drain) != nil {
			server.Close()
		}
	}()
	fmt.Fprintf(out, "Keep this terminal open. Open the link on this Mac, verify the app and account, then click Authorize for one export. Return here to follow the import.\nhttps://claude.ai/oauth/authorize?%s\n", query.Encode())
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-stopped:
		return nil, err
	case code := <-codes:
		if code == "" {
			return nil, errors.New("Claude export authorization declined")
		}
		return json.Marshal(map[string]string{"grant_type": "authorization_code", "code": code, "redirect_uri": redirect, "state": state, "client_id": clientID, "code_verifier": verifier})
	}
}

type claudeExport struct {
	client *http.Client
	grant  exportGrant
}

func (e *claudeExport) request(ctx context.Context, method, path string, payload []byte, result any) error {
	endpoint := "https://api.anthropic.com/v1/oauth/token"
	if payload == nil {
		endpoint = "https://claude.ai/api/oauth/organizations/" + e.grant.Organization.UUID + "/members/me/export_data" + path
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return errors.New("invalid Claude export request")
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("anthropic-version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+e.grant.Token)
		req.Header.Set("x-claudeai-expected-email", e.grant.Account.Email)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return errors.New("Claude export request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Claude export returned HTTP %d. Check export permission or import a downloaded ZIP", resp.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result) != nil {
		return errors.New("invalid Claude export response")
	}
	return nil
}

func (e *claudeExport) start(ctx context.Context, out io.Writer, clientID string) (string, error) {
	data, err := authorizeExport(ctx, out, clientID)
	if err != nil {
		return "", err
	}
	if err := e.request(ctx, "POST", "", data, &e.grant); err != nil {
		return "", err
	}
	if e.grant.Token == "" || !desktopID.MatchString(e.grant.Organization.UUID) || e.grant.Account.Email == "" || (e.grant.Scope != "" && e.grant.Scope != exportScope) {
		return "", errors.New("Claude did not return a valid personal export grant")
	}
	fmt.Fprintln(out, "Requesting your Claude export…")
	var job struct {
		ID    string `json:"export_id"`
		Delay int    `json:"poll_after_seconds"`
	}
	if err := e.request(ctx, "POST", "", nil, &job); err != nil {
		return "", err
	}
	if !exportID.MatchString(job.ID) {
		return "", errors.New("no downloadable export ID. Check your email for an export link")
	}
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Duration(min(30, max(3, job.Delay))) * time.Second):
		}
		var status struct {
			State string `json:"state"`
			Retry int    `json:"retry_after_seconds"`
		}
		if err := e.request(ctx, "GET", "/"+job.ID, nil, &status); err != nil {
			return "", err
		}
		switch status.State {
		case "ready":
			return job.ID, nil
		case "pending":
			job.Delay = status.Retry
		case "expired", "consumed":
			return "", errors.New("Claude export has expired or was already downloaded")
		default:
			return "", errors.New("unexpected Claude export status")
		}
	}
}

func (e *claudeExport) download(ctx context.Context, id, path string, remaining *int64) error {
	var signed struct {
		URL string `json:"signed_url"`
	}
	if !exportID.MatchString(id) {
		return errors.New("invalid Claude export ID")
	}
	if err := e.request(ctx, "POST", "/"+id+"/signed_url", nil, &signed); err != nil {
		return err
	}
	u, err := url.Parse(signed.URL)
	if err != nil || u.Scheme != "https" || u.Host != "storage.googleapis.com" || u.User != nil || u.Fragment != "" {
		return errors.New("unexpected Claude export download host")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", signed.URL, nil)
	if err != nil {
		return errors.New("invalid Claude export URL")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return errors.New("could not download Claude export")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("Claude export download returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > *remaining {
		return errors.New("Claude export exceeds 2 GiB. Download and import ZIPs separately")
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, err := io.Copy(file, io.LimitReader(resp.Body, *remaining+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil || n > *remaining || n == 0 {
		return errors.New("incomplete or oversized Claude export")
	}
	*remaining -= n
	return nil
}

func (e *claudeExport) archives(ctx context.Context, id, dir string) ([]string, error) {
	remaining := int64(exportSizeLimit)
	first := filepath.Join(dir, "export.zip")
	if err := e.download(ctx, id, first, &remaining); err != nil {
		return nil, err
	}
	if validExportZIP(first) {
		return []string{first}, nil
	}
	if exportSizeLimit-remaining > 1<<20 {
		return nil, errors.New("expected a Claude export ZIP or manifest")
	}
	data, err := os.ReadFile(first)
	if err != nil {
		return nil, err
	}
	var manifest struct {
		Files []struct {
			Category string `json:"category"`
			URL      string `json:"export_url"`
		} `json:"data_files"`
	}
	if json.Unmarshal(data, &manifest) != nil || len(manifest.Files) > 64 {
		return nil, errors.New("invalid Claude export manifest")
	}
	var paths []string
	for _, part := range manifest.Files {
		switch part.Category {
		case "", "conversations", "claude_ai_chats", "light_metadata", "projects":
		default:
			continue
		}
		u, err := url.Parse(part.URL)
		if err != nil || u.Scheme != "https" || u.Host != "claude.ai" || u.User != nil {
			return nil, errors.New("invalid Claude export part")
		}
		partID := path.Base(u.Path)
		path := filepath.Join(dir, fmt.Sprintf("part-%d.zip", len(paths)))
		if err := e.download(ctx, partID, path, &remaining); err != nil {
			return nil, err
		}
		if !validExportZIP(path) {
			return nil, errors.New("invalid Claude export ZIP part")
		}
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return nil, errors.New("no importable Claude export parts")
	}
	return paths, nil
}

func validExportZIP(path string) bool {
	z, err := zip.OpenReader(path)
	if err != nil {
		return false
	}
	defer z.Close()
	return len(z.File) > 0
}

func fetchClaudeExport(ctx context.Context, dir string, out io.Writer, clientID string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	client := auth.NewHTTPClient(10 * time.Minute)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	e := claudeExport{client: client}
	id, err := e.start(ctx, out, clientID)
	if err != nil {
		return nil, err
	}
	fmt.Fprintln(out, "Downloading Claude export into temporary storage…")
	return e.archives(ctx, id, dir)
}
