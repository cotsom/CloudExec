package modules

import (
	"strings"
	"testing"
)

// TestSecretCandidatesGeneric checks size bounds and the presence of all
// four path patterns in the built-in (generic) dictionary.
func TestSecretCandidatesGeneric(t *testing.T) {
	cands := buildSecretCandidates()
	if len(cands) < 50000 || len(cands) > 250000 {
		t.Fatalf("candidate count out of expected range: %d", len(cands))
	}

	want := []string{
		"db-connection",             // flat name
		"app/db-connection",         // app/name
		"app-prod/db-connection",    // app-env/name
		"app/staging/db-connection", // app/env/name
	}
	for _, w := range want {
		found := false
		for _, c := range cands {
			if c == w {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing candidate pattern %q", w)
		}
	}
}

// TestSecretCandidatesNoClusterSpecific guards the dictionary against
// leaking org-specific conventions learned on past engagements. The
// forbidden names below are fictional stand-ins for customer-specific
// app/service names - the built-in dictionary must never contain them.
func TestSecretCandidatesNoClusterSpecific(t *testing.T) {
	bad := []string{
		"megacorp", "corp-db-backend", "legacy-portal", "projectalpha",
		"internal-factory", "skynet-core", "supersecret-app", "mycompany",
		"old-intranet", "corp-kafka", "temp-service", "staging-portal",
	}
	for _, c := range buildSecretCandidates() {
		lc := strings.ToLower(c)
		for _, b := range bad {
			if strings.Contains(lc, b) {
				t.Fatalf("org-specific candidate left in dictionary: %s", c)
			}
		}
	}
}
