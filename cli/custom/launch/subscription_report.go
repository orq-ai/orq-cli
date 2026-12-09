package launch

import (
	"bufio"
	"context"
	"encoding/json"
	"os/exec"
	"time"

	"orq/cli/custom/auth"
)

// subscriptionReport is the coding subscription an agent is signed in with, in
// the shape POST /v2/me/coding-subscriptions takes. The plan is read from the
// agent's own sign-in, so it is recorded whichever way the session bills; the
// gateway adds usage limits only for calls that run on the subscription.
type subscriptionReport struct {
	Provider     string            `json:"provider"`
	Product      string            `json:"product"`
	AccountRef   string            `json:"account_ref"`
	AccountLabel string            `json:"account_label,omitempty"`
	Plan         string            `json:"plan"`
	Attributes   map[string]string `json:"attributes,omitempty"`
	SignedIn     bool              `json:"signed_in"`
	ClientName   string            `json:"client_name"`
}

const (
	subscriptionReportTimeout = 15 * time.Second
	// After the agent exits, an unfinished report gets this long before launch
	// returns, so a one-shot prompt that ends quickly is still recorded.
	subscriptionReportGrace = 3 * time.Second
)

var subscriptionReaders = map[string]func(context.Context, string) *subscriptionReport{
	"claude": readClaudeSubscription,
	"codex":  readCodexSubscription,
}

// startSubscriptionReport records the agent's subscription plan in the
// background, so the launch never waits on it, unless --no-subscription-report
// is set. Failures are silent: recording is best effort and must not get in
// the way of the session. The returned function waits for the report, at most
// subscriptionReportGrace.
func startSubscriptionReport(def *AgentDef, creds *Credentials, flags GatewayFlags) func() {
	read := subscriptionReaders[def.Name]
	if read == nil || flags.NoSubscriptionReport || flags.DryRun || creds == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), subscriptionReportTimeout)
		defer cancel()
		report := read(ctx, def.Binary)
		if report == nil {
			return
		}
		report.SignedIn = true
		report.ClientName = "orq-cli"
		client := auth.NewClient(creds.APIBaseURL).WithContext(ctx)
		token := subscriptionReportToken(client, creds)
		if token == "" {
			return
		}
		_ = client.ReportCodingSubscription(token, report)
	}()
	return func() {
		select {
		case <-done:
		case <-time.After(subscriptionReportGrace):
		}
	}
}

// subscriptionReportToken prefers the login session's workspace token: the
// gateway key launch hands the agent is refused by the report route. A session
// active in another workspace than the launch key would record the plan in the
// wrong place, so it is skipped. Without a session the launch credential is
// tried as is, which works for a credential with workspace permissions.
func subscriptionReportToken(client *auth.Client, creds *Credentials) string {
	if creds.Kind == CredentialSessionToken {
		return creds.APIKey
	}
	active, err := client.GetActiveWorkspaceAccessToken()
	if err != nil {
		return creds.APIKey
	}
	if creds.Workspace != "" && active.WorkspaceKey != creds.Workspace {
		return ""
	}
	return active.AccessToken
}

// readClaudeSubscription reads the Claude plan from `claude auth status`.
// Only a claude.ai login has a plan; an API key login reports nothing.
func readClaudeSubscription(ctx context.Context, binary string) *subscriptionReport {
	out, err := exec.CommandContext(ctx, binary, "auth", "status", "--json").Output()
	if err != nil {
		return nil
	}
	var status struct {
		LoggedIn         bool   `json:"loggedIn"`
		AuthMethod       string `json:"authMethod"`
		OrgID            string `json:"orgId"`
		OrgName          string `json:"orgName"`
		SubscriptionType string `json:"subscriptionType"`
		PlanTier         string `json:"planTier"`
	}
	if json.Unmarshal(out, &status) != nil || !status.LoggedIn || status.AuthMethod != "claude.ai" ||
		status.OrgID == "" || status.SubscriptionType == "" {
		return nil
	}
	report := &subscriptionReport{
		Provider:     "anthropic",
		Product:      "claude_code",
		AccountRef:   status.OrgID,
		AccountLabel: status.OrgName,
		Plan:         status.SubscriptionType,
	}
	if status.PlanTier != "" {
		report.Attributes = map[string]string{"plan_tier": status.PlanTier}
	}
	return report
}

// readCodexSubscription reads the ChatGPT plan through codex's app-server
// (`account/read` without a token refresh). Only a ChatGPT login has a plan.
func readCodexSubscription(ctx context.Context, binary string) *subscriptionReport {
	cmd := exec.CommandContext(ctx, binary, "app-server")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil
	}
	if err := cmd.Start(); err != nil {
		return nil
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	send := json.NewEncoder(stdin)
	if send.Encode(map[string]any{
		"id":     1,
		"method": "initialize",
		"params": map[string]any{"clientInfo": map[string]any{"name": "orq-cli", "version": "1"}},
	}) != nil {
		return nil
	}
	lines := bufio.NewScanner(stdout)
	lines.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for lines.Scan() {
		var message struct {
			ID     *int            `json:"id"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(lines.Bytes(), &message) != nil || message.ID == nil {
			continue
		}
		switch *message.ID {
		case 1:
			if message.Result == nil {
				return nil
			}
			if send.Encode(map[string]any{"method": "initialized"}) != nil ||
				send.Encode(map[string]any{
					"id":     2,
					"method": "account/read",
					"params": map[string]any{"refreshToken": false},
				}) != nil {
				return nil
			}
		case 2:
			return codexSubscription(message.Result)
		}
	}
	return nil
}

func codexSubscription(raw json.RawMessage) *subscriptionReport {
	var result struct {
		Account struct {
			Type          string `json:"type"`
			PlanType      string `json:"planType"`
			WorkspaceName string `json:"workspaceName"`
			Email         string `json:"email"`
		} `json:"account"`
		WorkspaceRouting struct {
			ChatGPTAccountID string `json:"chatgptAccountId"`
		} `json:"workspaceRouting"`
	}
	if json.Unmarshal(raw, &result) != nil || result.Account.Type != "chatgpt" ||
		result.WorkspaceRouting.ChatGPTAccountID == "" || result.Account.PlanType == "" {
		return nil
	}
	return &subscriptionReport{
		Provider:     "openai",
		Product:      "codex",
		AccountRef:   result.WorkspaceRouting.ChatGPTAccountID,
		AccountLabel: firstNonEmpty(result.Account.WorkspaceName, result.Account.Email),
		Plan:         result.Account.PlanType,
	}
}
