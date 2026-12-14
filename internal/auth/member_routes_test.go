package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// B54.15: a member's token reads the workspace's agents, their balances and activity, and its approvals, and nothing
// else. The test walks every GET route registered in cmd/lens and internal/api and asks Authenticate, with a live
// member's token, which it reaches.

// memberReaches are the GET routes a member's token reaches, spelled as they are registered.
var memberReaches = []string{
	"/v1/auth/me",
	"/v1/workspaces/{wsID}/name",
	"/v1/workspaces/{wsID}/agents",
	"/v1/workspaces/{wsID}/agents/statement",
	"/v1/workspaces/{wsID}/agents/approvals",
	"/v1/workspaces/{wsID}/agents/approvals/{approvalID}",
	"/v1/workspaces/{wsID}/agents/{agentID}/summary",
	"/v1/workspaces/{wsID}/agents/{agentID}/analytics",
	"/v1/workspaces/{wsID}/agents/{agentID}/statement",
	"/v1/workspaces/{wsID}/agents/{agentID}/wallet",
	"/v1/workspaces/{wsID}/agents/{agentID}/wallets",
	"/v1/workspaces/{wsID}/agents/{agentID}/wallet/activity",
	"/v1/workspaces/{wsID}/agents/{agentID}/wallet/statement",
}

var getRegistration = regexp.MustCompile(`\b\w+\.(?:With\([^)]*\)\.)?Get\("(/[^"]*)"`)

// registeredGETs is every path a GET is registered on in cmd/lens and internal/api.
func registeredGETs(t *testing.T) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, dir := range []string{"cmd/lens", "internal/api"} {
		files, err := filepath.Glob(filepath.Join("..", "..", dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("list %s: %v (%d files)", dir, err, len(files))
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range getRegistration.FindAllStringSubmatch(string(src), -1) {
				seen[m[1]] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	if len(out) < 300 {
		t.Fatalf("found %d GET routes: the walk is not reading the router", len(out))
	}
	return out
}

var routeParam = regexp.MustCompile(`\{[^}]*\}`)

func TestMemberToken_ReachesOnlyTheMemberRoutes(t *testing.T) {
	key, err := GenerateECKey()
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager("", key, nil, nil).WithMemberCheck(func(context.Context, string, string) (bool, error) { return true, nil })
	tok, err := GenerateToken("ws1", "mem_1", []string{ScopeAnalytics, ScopeMember}, key, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	try := func(method, path string) error {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		_, err := m.Authenticate(req)
		return err
	}

	routes := registeredGETs(t)
	registered := map[string]bool{}
	for _, route := range routes {
		registered[route] = true
		path := routeParam.ReplaceAllString(route, "ws1")
		path = strings.TrimSuffix(path, "/*") + strings.Repeat("/x/y", strings.Count(route, "/*"))
		want := false
		for _, r := range memberReaches {
			want = want || r == route
		}
		err := try(http.MethodGet, path)
		switch {
		case want && err != nil:
			t.Errorf("a member reads GET %s: err = %v, want none", route, err)
		case !want && !errors.Is(err, ErrMemberRoute):
			t.Errorf("a member reads GET %s: err = %v, want ErrMemberRoute", route, err)
		}
	}
	for _, r := range memberReaches {
		if !registered[r] {
			t.Errorf("member route %s is not registered: the list names a route the binary does not serve", r)
		}
	}

	// The owner's own reads named by the item stay the owner's.
	for _, p := range []string{"/v1/audit/export", "/v1/sessions", "/v1/workspaces/ws1/api-keys", "/v1/workspaces/ws1/agents/keys",
		"/v1/workspaces/ws1/verification", "/v1/workspaces/ws1/plan", "/v1/money/plan"} {
		if err := try(http.MethodGet, p); !errors.Is(err, ErrMemberRoute) {
			t.Errorf("a member reads GET %s: err = %v, want ErrMemberRoute", p, err)
		}
	}
	// HEAD reads what GET does; an escaped path or an empty segment is refused; a write stays refused as before.
	if err := try(http.MethodHead, "/v1/workspaces/ws1/agents"); err != nil {
		t.Errorf("HEAD on the agents = %v, want none", err)
	}
	for _, p := range []string{"/v1/workspaces/ws1/agents/agt_1%2Fwallet", "/v1/workspaces/ws1/agents/", "/v1/workspaces//agents"} {
		if err := try(http.MethodGet, p); !errors.Is(err, ErrMemberRoute) {
			t.Errorf("a member reads GET %s: err = %v, want ErrMemberRoute", p, err)
		}
	}
	if err := try(http.MethodPost, "/v1/workspaces/ws1/agents"); !errors.Is(err, ErrMemberReadOnly) {
		t.Errorf("a member writes the agents: err = %v, want ErrMemberReadOnly", err)
	}
}
