package auth

import (
	"errors"
	"net/http"
	"strings"
)

// member.go — B54.15: a member's token (ScopeMember, B52.35) reads only what MemberRoutes name. The check lives in
// Authenticate, as a role session's and a partner key's do, so every handler, behind AuthMiddleware or calling
// Authenticate itself, refuses a member the rest: the workspace's keys, sessions, audit export, verification, billing
// and everything else stay the owner's.

// MemberRoutes are the only paths a member's token reads: the workspace's name, its agents, their balances and
// activity, and the approvals waiting on them. "*" is one segment. The docs (/openapi.json) are public and need no token.
var MemberRoutes = []string{
	"/v1/auth/me",
	"/v1/workspaces/*/name",
	"/v1/workspaces/*/agents",
	"/v1/workspaces/*/agents/statement",
	"/v1/workspaces/*/agents/approvals",
	"/v1/workspaces/*/agents/approvals/*",
	"/v1/workspaces/*/agents/*/summary",
	"/v1/workspaces/*/agents/*/analytics",
	"/v1/workspaces/*/agents/*/statement",
	"/v1/workspaces/*/agents/*/wallet",
	"/v1/workspaces/*/agents/*/wallets",
	"/v1/workspaces/*/agents/*/wallet/activity",
	"/v1/workspaces/*/agents/*/wallet/statement",
}

// ErrMemberRoute is a member's token reading something MemberRoutes do not name. Answered 403.
var ErrMemberRoute = errors.New("auth: a member of this workspace may only read its agents, their money and its approvals")

// MemberAllows reports whether a member's token may make a method request of path.
func MemberAllows(method, path string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	segs := strings.Split(path, "/")
	for _, s := range segs[1:] {
		if s == "" {
			return false
		}
	}
	return matchesAny(MemberRoutes, segs)
}
