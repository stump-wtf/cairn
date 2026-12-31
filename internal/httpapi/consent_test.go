package httpapi

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stump-wtf/cairn/internal/oauth"
)

// TestConsentTemplateShowsOriginAndUnverifiedMarker pins the consent template
// half of audit finding A14 (SPEC-0023 REQ "Closing the Audited Surfaces"):
// the visible page shows the redirect origin, and a dynamically registered
// (unverified) client carries the Unverified marker while a verified one does
// not. The integration suite covers the same flow end to end over HTTP.
func TestConsentTemplateShowsOriginAndUnverifiedMarker(t *testing.T) {
	s := newWebServer(t)
	render := func(t *testing.T, vm consentView) string {
		t.Helper()
		var sb strings.Builder
		if err := s.webTmpl.ExecuteTemplate(&sb, "consent", vm); err != nil {
			t.Fatalf("render consent: %v", err)
		}
		return sb.String()
	}
	const redirectURI = "https://claude.example/oauth/callback"
	inputs := regexp.MustCompile(`<input[^>]*>`)

	unverified := render(t, consentView{
		ClientName:     "Claude Code",
		RedirectURI:    redirectURI,
		RedirectOrigin: oauth.RedirectOrigin(redirectURI),
		Unverified:     true,
		Scopes:         []consentScopeView{{Value: oauth.ScopeArtifactsRead, Label: oauth.ConsentLine(oauth.ScopeArtifactsRead)}},
	})
	visible := inputs.ReplaceAllString(unverified, "")
	if !strings.Contains(visible, `<code>https://claude.example</code>`) {
		t.Errorf("consent page missing visible redirect origin:\n%s", visible)
	}
	if !strings.Contains(visible, "Unverified") {
		t.Errorf("consent page missing Unverified marker:\n%s", visible)
	}
	if strings.Contains(visible, redirectURI) {
		t.Error("consent page shows the full redirect URI, want only its origin")
	}

	verified := render(t, consentView{
		ClientName:     "Verified Client",
		RedirectURI:    redirectURI,
		RedirectOrigin: oauth.RedirectOrigin(redirectURI),
		Unverified:     false,
		Scopes:         []consentScopeView{{Value: oauth.ScopeArtifactsRead, Label: oauth.ConsentLine(oauth.ScopeArtifactsRead)}},
	})
	if !strings.Contains(verified, `<code>https://claude.example</code>`) {
		t.Errorf("verified consent page missing redirect origin:\n%s", verified)
	}
	if strings.Contains(verified, "Unverified") {
		t.Error("verified client was marked Unverified")
	}
}
