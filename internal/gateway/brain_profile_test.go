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

	if qa.Issuer != "https://id.qa.hepinfra.dev" || qa.AccountsAPI != "https://api.accounts.qa.hepinfra.dev" {
		t.Fatal("the shared QA sign-in is not using the deployed Accounts hosts")
	}

	if _, ok := qa.ForChatDevice().Audience(gateway.AudienceBrain); ok {
		t.Fatal("a Chat device must not be able to mint for Brain")
	}

	const issuer = "http://127.0.0.1:8090"

	local, _, err := qa.Override(config.Source{"HEP_ISSUER_URL": issuer})
	if err != nil {
		t.Fatal(err)
	}

	if local.Issuer != issuer || local.SessionName() == qa.SessionName() {
		t.Fatal("the issuer override did not select a separate credential")
	}

	// The old realm's partial overrides still used its other compiled origins.
	previous, _, err := (gateway.Profile{Name: "qa"}).Override(config.Source{"HEP_ISSUER_URL": issuer})
	if err != nil {
		t.Fatal(err)
	}

	if previous.StoreName() == local.StoreName() || qa.SessionName() == "session-qa" ||
		qa.Provider == "hep-qa" {
		t.Fatal("the new QA hosts must not inherit earlier QA credentials")
	}

	prod, err := gateway.LookupProfile("prod")
	if err != nil || prod.SessionName() != "session-prod" || prod.Provider != "hep" ||
		prod.Issuer != "https://id.hep.dev" || prod.BrainAPI != "https://api.brain.hep.dev" {
		t.Fatal("the QA move changed production")
	}
}
