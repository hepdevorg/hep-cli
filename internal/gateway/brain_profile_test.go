package gateway_test

import (
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

func TestBrainUsesItsQAAPIAndIssuer(t *testing.T) {
	qa, err := gateway.LookupProfile("qa")
	if err != nil {
		t.Fatal(err)
	}

	if qa.BrainAPI != "https://api.brain.qa.hepinfra.dev" {
		t.Fatalf("Brain QA API = %q", qa.BrainAPI)
	}

	if qa.ForBrainCLI().Issuer != "https://id.qa.hepinfra.dev" {
		t.Fatal("Brain sign-in is not using the deployed QA Accounts issuer")
	}

	const issuer = "http://127.0.0.1:8090"

	local, _, err := qa.Override(config.Source{"HEP_ISSUER_URL": issuer})
	if err != nil {
		t.Fatal(err)
	}

	if local.ForBrainCLI().Issuer != issuer || qa.ForBrainCLI().Issuer == qa.Issuer {
		t.Fatal("Brain issuer did not respect the fixture override or changed the shared QA sign-in")
	}
}
