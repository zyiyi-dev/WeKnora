package mcp

import (
	"errors"
	"net/url"
	"os"
	"strings"
)

const oauthCallbackPath = "/api/v1/mcp-oauth/callback"

// ValidateRedirectURI checks the workspace-wide redirect. Only server
// configuration can determine the public address, including any proxy prefix.
func ValidateRedirectURI(raw string) (string, error) {
	return validateRedirectURI(raw, externalBaseURL())
}

func externalBaseURL() string {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("APP_EXTERNAL_URL")), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(os.Getenv("FRONTEND_BASE_URL")), "/")
	}
	return base
}

func validateRedirectURI(raw, base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		strings.ContainsAny(base, "\\?#\r\n\t") || u.RawPath != "" {
		return "", errors.New("configure APP_EXTERNAL_URL to enable MCP OAuth")
	}
	if raw != base+oauthCallbackPath {
		return "", errors.New("redirect_uri must match the configured MCP callback")
	}
	return raw, nil
}

// ValidateAuthorizationURL ensures the browser-facing OAuth authorization URL
// uses an HTTP(S) scheme with a concrete host, blocking javascript:, data:,
// vbscript: and other script-executing schemes from malicious MCP servers.
func ValidateAuthorizationURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed != raw || strings.ContainsAny(trimmed, "\\\r\n\t") {
		return errors.New("OAuth authorization URL is invalid")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return errors.New("OAuth authorization URL is invalid")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "https" && scheme != "http") || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return errors.New("OAuth authorization URL must use an http or https URL")
	}
	return nil
}

// PairOrigin is the only allowed origin for submitting a browser pairing code.
func PairOrigin() string {
	base := externalBaseURL()
	if _, err := validateRedirectURI(base+oauthCallbackPath, base); err != nil {
		return ""
	}
	u, _ := url.Parse(base)
	return u.Scheme + "://" + u.Host
}
