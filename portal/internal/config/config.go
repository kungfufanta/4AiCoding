// Package config reads the Portal's configuration from the
// environment (PORTAL_PLAN 6/S0: "cmd/portal: đọc config từ env").
// Every knob is a PORTAL_* variable with a documented default; only
// PORTAL_DATABASE_URL is required.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Config is the resolved process configuration.
type Config struct {
	// Addr is the HTTP listen address, PORTAL_ADDR (default ":8080").
	Addr string
	// DatabaseURL is the Postgres connection string,
	// PORTAL_DATABASE_URL (required; the process refuses to start
	// without it).
	DatabaseURL string
	// Debug turns on debug logging, PORTAL_DEBUG.
	Debug bool

	// PublicURL is the externally reachable base URL of the BFF /
	// API (PORTAL_PUBLIC_URL, e.g. https://app.example.com). S1 uses
	// it for the OIDC redirect and secure cookie attributes.
	PublicURL string
	// SessionTTL is the web-session lifetime, PORTAL_SESSION_TTL
	// (default 12h).
	SessionTTL time.Duration

	// OIDC settings (S1 login). Empty values simply leave the
	// login route unavailable in S0.
	OIDCIssuer       string // PORTAL_OIDC_ISSUER
	OIDCClientID     string // PORTAL_OIDC_CLIENT_ID
	OIDCClientSecret string // PORTAL_OIDC_CLIENT_SECRET

	// DBRole is the non-owner role pooled connections assume (SET
	// ROLE) so RLS applies even when the login user is the table
	// owner. PORTAL_DB_ROLE, default "portal_app"; set to "-" (or
	// "") to disable.
	DBRole string

	// Bootstrap password login (owner decision 2026-11-11: local
	// admin so the dashboard is reachable without an IdP).
	AdminUsername string // PORTAL_ADMIN_USERNAME, default "admin"
	// AdminPassword is the password for the bootstrap login,
	// PORTAL_ADMIN_PASSWORD. There is no default: unset (or "-")
	// disables the password login (SSO-only, PORTAL_PLAN 1.4). When
	// set it must be at least MinAdminPasswordLen characters. The
	// stored hash converges to this value on every boot; that is the
	// rotation mechanism.
	AdminPassword string
	// AdminEmail is the admin user's directory email,
	// PORTAL_ADMIN_EMAIL (default "admin@portal.local").
	AdminEmail string
	// PasswordLogin reports whether the local login endpoint is
	// served. Derived from AdminPassword != "-".
	PasswordLogin bool

	// Platform org (RLS plan §4.1, §7 R1): exactly one org with
	// kind='platform' exists; its members are the platform staff.
	// EnsurePlatformOrg seeds it at boot and assigns the bootstrap
	// admin as owner. PlatformOrgSlug is PORTAL_PLATFORM_ORG_SLUG
	// (default "devhub"); PlatformOrgName is
	// PORTAL_PLATFORM_ORG_NAME (default "Devhub Solutions").
	PlatformOrgSlug string
	PlatformOrgName string

	// Platform LLM connection for the Chat page (AGENT_PLAN 5.2.1:
	// WebHub glm-4.6 is the free default). The chat routes answer
	// 503 chat_not_configured until an API key is set; A2 replaces
	// this with per-org model connections.
	LLMBaseURL string   // PORTAL_DEFAULT_LLM_BASE_URL
	LLMModel   string   // PORTAL_DEFAULT_LLM_MODEL, default glm-4.6 (or the first of LLMModels)
	LLMModels  []string // PORTAL_DEFAULT_LLM_MODELS, comma list for the Chat model picker
	LLMFlavor  string   // PORTAL_DEFAULT_LLM_FLAVOR: webhub | generic
	LLMAPIKey  string   // PORTAL_DEFAULT_LLM_API_KEY (secret; never logged)
	// SandboxdURL is the base URL of the sandboxd control plane the
	// gateway proxies to (PORTAL_SANDBOXD_URL, e.g.
	// http://sandboxd:9191). Empty (with SandboxdAPIKey) disables the
	// whole S3 surface: /v1/sandboxes* answers 503 and the dashboard
	// Sandboxes page reports "not connected" instead of listing.
	SandboxdURL string
	// SandboxdAPIKey is the sandboxd API key the gateway calls with
	// (PORTAL_SANDBOXD_API_KEY). In production this key carries the
	// require_external flag (P3a) so an untagged create is impossible;
	// a dev sandboxd built without its auth store ignores the header.
	SandboxdAPIKey string
	// SandboxdWebhookSecret verifies X-Sandboxd-Signature on the
	// lifecycle webhook (PORTAL_SANDBOXD_WEBHOOK_SECRET). Empty
	// disables the webhook receiver (404).
	SandboxdWebhookSecret string
	// SandboxdTimeout bounds one gateway call to sandboxd,
	// PORTAL_SANDBOXD_TIMEOUT (default 30s; the streaming proxies and
	// long execs are exempt — they honor the request context).
	SandboxdTimeout time.Duration
	// AgentWorkers is the number of in-process agent workers
	// (PORTAL_AGENT_WORKERS, default 2; "0" disables them entirely —
	// the `portal agent-worker` subcommand runs them instead, A6 will
	// move them to a separate Deployment). AGENT_PLAN_A3 decision §2-4.
	AgentWorkers int

	// SignupEnabled controls whether the SSO login button on the
	// landing page exposes the "Đăng ký" surface (issue #80). When
	// true (default), GET /auth/login?signup=1 adds prompt=create to
	// the OIDC redirect so Zitadel lands on the account-creation
	// screen, and GET /auth/methods reports signup=true so the SPA
	// renders the button. When false the signup param is ignored and
	// /auth/methods reports signup=false (the button stays hidden).
	// SSO must still be configured (OIDCIssuer != "") for either
	// surface to be useful.
	SignupEnabled bool
}

// DefaultLLMBaseURL is the WebHub endpoint chosen as the free default
// (AGENT_PLAN 5.2.1).
const DefaultLLMBaseURL = "https://h11hp9dd1y90-d.space-z.ai/v1"

// ChatEnabled reports whether the platform LLM connection is usable.
func (c Config) ChatEnabled() bool { return c.LLMBaseURL != "" && c.LLMAPIKey != "" }

// MinAdminPasswordLen is the shortest PORTAL_ADMIN_PASSWORD accepted.
const MinAdminPasswordLen = 12

// Parse reads the environment (from getenv, swapped in tests) and
// returns the resolved config, validating what it can up front.
func Parse(getenv func(string) string) (Config, error) {
	cfg := Config{
		Addr:             firstNonEmpty(getenv("PORTAL_ADDR"), ":8080"),
		DatabaseURL:      strings.TrimSpace(getenv("PORTAL_DATABASE_URL")),
		Debug:            isTrue(getenv("PORTAL_DEBUG")),
		PublicURL:        strings.TrimRight(strings.TrimSpace(getenv("PORTAL_PUBLIC_URL")), "/"),
		OIDCIssuer:       strings.TrimSpace(getenv("PORTAL_OIDC_ISSUER")),
		OIDCClientID:     strings.TrimSpace(getenv("PORTAL_OIDC_CLIENT_ID")),
		OIDCClientSecret: getenv("PORTAL_OIDC_CLIENT_SECRET"),
		SessionTTL:       12 * time.Hour,
	}
	// "-" explicitly disables the SET ROLE switch (local psql-style
	// debugging); the default is the portal_app role.
	switch role := strings.TrimSpace(getenv("PORTAL_DB_ROLE")); role {
	case "":
		cfg.DBRole = "portal_app"
	case "-":
		cfg.DBRole = ""
	default:
		cfg.DBRole = role
	}
	// Bootstrap password login. Off unless PORTAL_ADMIN_PASSWORD is
	// set: a built-in default password on a public deployment is an
	// open door (it was admin/admin123 before P0).
	cfg.AdminUsername = firstNonEmpty(strings.TrimSpace(getenv("PORTAL_ADMIN_USERNAME")), "admin")
	cfg.AdminEmail = firstNonEmpty(strings.TrimSpace(getenv("PORTAL_ADMIN_EMAIL")), "admin@portal.local")
	// Platform org identity (RLS plan §4.1): defaults match the plan
	// (slug devhub, name Devhub Solutions).
	cfg.PlatformOrgSlug = firstNonEmpty(strings.TrimSpace(getenv("PORTAL_PLATFORM_ORG_SLUG")), "devhub")
	cfg.PlatformOrgName = firstNonEmpty(strings.TrimSpace(getenv("PORTAL_PLATFORM_ORG_NAME")), "Devhub Solutions")
	switch pw := getenv("PORTAL_ADMIN_PASSWORD"); pw {
	case "", "-":
		cfg.AdminPassword, cfg.PasswordLogin = "", false
	default:
		if len(pw) < MinAdminPasswordLen {
			return cfg, fmt.Errorf("PORTAL_ADMIN_PASSWORD must be at least %d characters (or unset to disable the password login)", MinAdminPasswordLen)
		}
		cfg.AdminPassword, cfg.PasswordLogin = pw, true
	}
	cfg.LLMBaseURL = strings.TrimRight(firstNonEmpty(strings.TrimSpace(getenv("PORTAL_DEFAULT_LLM_BASE_URL")), DefaultLLMBaseURL), "/")
	for _, m := range strings.Split(getenv("PORTAL_DEFAULT_LLM_MODELS"), ",") {
		if m = strings.TrimSpace(m); m != "" && !slices.Contains(cfg.LLMModels, m) {
			cfg.LLMModels = append(cfg.LLMModels, m)
		}
	}
	firstModel := ""
	if len(cfg.LLMModels) > 0 {
		firstModel = cfg.LLMModels[0]
	}
	cfg.LLMModel = firstNonEmpty(strings.TrimSpace(getenv("PORTAL_DEFAULT_LLM_MODEL")), firstModel, "glm-4.6")
	if len(cfg.LLMModels) > 0 && !slices.Contains(cfg.LLMModels, cfg.LLMModel) {
		cfg.LLMModels = append([]string{cfg.LLMModel}, cfg.LLMModels...)
	}
	cfg.LLMAPIKey = strings.TrimSpace(getenv("PORTAL_DEFAULT_LLM_API_KEY"))
	switch f := strings.ToLower(strings.TrimSpace(getenv("PORTAL_DEFAULT_LLM_FLAVOR"))); f {
	case "", "webhub":
		cfg.LLMFlavor = "webhub"
	case "generic":
		cfg.LLMFlavor = "generic"
	default:
		return cfg, fmt.Errorf("PORTAL_DEFAULT_LLM_FLAVOR: want webhub or generic, got %q", f)
	}
	if !strings.HasPrefix(cfg.LLMBaseURL, "https://") && !strings.HasPrefix(cfg.LLMBaseURL, "http://") {
		return cfg, fmt.Errorf("PORTAL_DEFAULT_LLM_BASE_URL must be an http(s) URL")
	}
	// OpenAI-compatible endpoints live under /v1; a bare host (e.g. the
	// WebHub link copied without /v1) would POST to {host}/chat/completions
	// and get the hub's HTML 404. Add /v1 only when there is no path at all.
	// The query is kept: the z.ai sandbox hub routes by ?XTransformPort=3003.
	if u, err := url.Parse(cfg.LLMBaseURL); err == nil && (u.Path == "" || u.Path == "/") {
		u.Path = "/v1"
		cfg.LLMBaseURL = u.String()
	}
	if v := getenv("PORTAL_SESSION_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return cfg, fmt.Errorf("PORTAL_SESSION_TTL: invalid duration %q", v)
		}
		cfg.SessionTTL = d
	}
	cfg.SandboxdURL = strings.TrimRight(strings.TrimSpace(getenv("PORTAL_SANDBOXD_URL")), "/")
	cfg.SandboxdAPIKey = strings.TrimSpace(getenv("PORTAL_SANDBOXD_API_KEY"))
	cfg.SandboxdWebhookSecret = getenv("PORTAL_SANDBOXD_WEBHOOK_SECRET")
	cfg.SandboxdTimeout = 30 * time.Second
	if v := getenv("PORTAL_SANDBOXD_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return cfg, fmt.Errorf("PORTAL_SANDBOXD_TIMEOUT: invalid duration %q", v)
		}
		cfg.SandboxdTimeout = d
	}
	// Agent workers: default 2, "0" turns them off (decision §2-4).
	cfg.AgentWorkers = 2
	if v := strings.TrimSpace(getenv("PORTAL_AGENT_WORKERS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("PORTAL_AGENT_WORKERS: want a non-negative integer, got %q", v)
		}
		cfg.AgentWorkers = n
	}
	// Signup surface (issue #80): default on, "0"/"false" turns it
	// off — the landing page hides the Đăng ký button and /auth/login
	// ignores ?signup=1.
	cfg.SignupEnabled = true
	if v := strings.TrimSpace(getenv("PORTAL_SIGNUP_ENABLED")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, fmt.Errorf("PORTAL_SIGNUP_ENABLED: want a boolean, got %q", v)
		}
		cfg.SignupEnabled = b
	}
	if cfg.DatabaseURL == "" {
		return cfg, errors.New("PORTAL_DATABASE_URL is required (postgres://user:pass@host:5432/db)")
	}
	return cfg, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func isTrue(v string) bool {
	b, err := strconv.ParseBool(v)
	return err == nil && b
}
