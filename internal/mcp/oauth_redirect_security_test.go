package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFrontendRedirectIsApplicationRelative(t *testing.T) {
	t.Setenv("APP_EXTERNAL_URL", "")
	for _, raw := range []string{
		"https://evil.example/", "//evil.example/", `/\evil.example/`, "/%2fexample.com",
		"/%2f%2fevil.com", "/%2F%2Fevil.com", "/%5cexample.com", "/%5c%5cevil.com",
		"javascript:alert(1)", " /example", "/\nexample",
	} {
		_, err := validateFrontendRedirect(raw)
		require.Error(t, err, raw)
	}
	for _, raw := range []string{"/", "/embed/channel?theme=dark", "/prefix/settings"} {
		result, err := validateFrontendRedirect(raw)
		require.NoError(t, err)
		require.Equal(t, raw, result)
	}
}

func TestFrontendRedirectAllowsOnlyConfiguredOrigin(t *testing.T) {
	t.Setenv("APP_EXTERNAL_URL", "https://app.example/prefix")
	_, err := validateFrontendRedirect("https://app.example/prefix/settings")
	require.NoError(t, err)
	for _, raw := range []string{
		"https://app.example.evil.example/", "http://app.example/", "https://app.example:444/",
	} {
		_, err = validateFrontendRedirect(raw)
		require.Error(t, err)
	}
}

// OAuth authorization URLs returned to the browser must use an explicit
// http(s) scheme with a concrete host.
func TestValidateAuthorizationURLRejectsNonHTTPSchemes(t *testing.T) {
	for _, bad := range []string{
		"",
		"javascript:alert(1)",
		"javascript://login?%0aalert(document.domain)//",
		"JAVASCRIPT:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"vbscript:msgbox(1)",
		"file:///etc/passwd",
		"/relative/authorize",
		"//evil.example/authorize",
		"https://user:pass@auth.example/authorize",
		"https://auth.example/authorize\nX-Injected: 1",
		"https://auth.example\\evil",
		" https://auth.example/authorize",
	} {
		require.Error(t, ValidateAuthorizationURL(bad), bad)
	}
	for _, ok := range []string{
		"https://auth.example.com/oauth/authorize?client_id=abc&state=xyz",
		"http://127.0.0.1:8080/authorize?state=xyz",
	} {
		require.NoError(t, ValidateAuthorizationURL(ok), ok)
	}
}
