package launch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func wirePersistentGateway(t *testing.T, headers string) map[string]string {
	t.Helper()
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")
	body := `{"env":{"ANTHROPIC_BASE_URL":"https://api.orq.ai/v3/anthropic","ANTHROPIC_CUSTOM_HEADERS":` + strconvQuote(headers) + `}}`
	if err := os.WriteFile(settings, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ClaudeSettingsGatewayOwnershipPath(settings), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string]string{"CLAUDE_CONFIG_DIR": dir}
}

func strconvQuote(s string) string { return `"` + strings.ReplaceAll(s, "\n", `\n`) + `"` }

func TestPersistentGatewayWarnings(t *testing.T) {
	cases := []struct {
		name    string
		headers string
		flags   GatewayFlags
		want    string
	}{
		{"no-gateway overridden", "", GatewayFlags{}, "--no-gateway has no effect"},
		{"subscription settings, workspace launch", "x-orq-api-key: k", routerFlags(GatewayFlags{}), "bills to your subscription"},
		{"workspace settings, subscription launch", "", routerFlags(GatewayFlags{Subscription: true}), "--subscription has no effect"},
		{"matching modes", "", routerFlags(GatewayFlags{}), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := claudeCtx(wirePersistentGateway(t, tc.headers), tc.flags)
			got := strings.Join(persistentGatewayWarnings(ctx), "\n")
			if tc.want == "" {
				if got != "" {
					t.Fatalf("unexpected warning: %s", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) || !strings.Contains(got, "orq disconnect claude gateway") {
				t.Fatalf("got %q, want it to contain %q and the undo", got, tc.want)
			}
		})
	}
}

func TestPersistentGatewayIgnoresHandWrittenRoute(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://mine.example"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := claudeCtx(map[string]string{"CLAUDE_CONFIG_DIR": dir}, GatewayFlags{})
	if w := persistentGatewayWarnings(ctx); len(w) != 0 {
		t.Fatalf("a route orq did not write is not orq's to explain: %v", w)
	}
}

// The settings route decides who pays, so launch must not also claim the opposite.
func TestPersistentGatewayReplacesLaunchBillingLine(t *testing.T) {
	ctx := claudeCtx(wirePersistentGateway(t, "x-orq-api-key: k"), routerFlags(GatewayFlags{}))
	plan, err := resolveClaude(ctx)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(plan.Warnings, "\n")
	if !strings.Contains(all, "bills to your subscription") {
		t.Fatalf("missing the settings.json warning:\n%s", all)
	}
	if strings.Contains(all, "usage bills to the workspace") || strings.Contains(all, "not your Claude subscription") {
		t.Fatalf("launch still claims the workspace pays:\n%s", all)
	}
}
