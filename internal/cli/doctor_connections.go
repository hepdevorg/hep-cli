package cli

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	accountapi "github.com/hepdevorg/hep-cli/pkg/accounts"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// A report from an extension never establishes a current connection, even
// immediately after it was written. Sign-outs need not run the extension.
func (d *doctorReport) historical(at, reason string) doctorCheck {
	observed, err := time.Parse(time.RFC3339, at)
	if err != nil || observed.After(d.Observed) {
		return finding("unknown", "invalid_report_time", "extension_report", "inspect_in_harness")
	}

	age := d.Observed.Sub(observed)
	check := finding("unknown", reason, "extension_report", "inspect_in_harness")

	check.Age = new(int64(age / time.Second))
	if age >= time.Hour {
		check.State = "stale"
	}

	return check
}

type gatewayChecks struct {
	session, workspace, catalog doctorCheck
}

func sameChecks(check doctorCheck) gatewayChecks {
	return gatewayChecks{session: check, workspace: check, catalog: check}
}

func (d *doctorReport) extensionChecks(r *gatewayRun, install *gateway.Install) gatewayChecks {
	report, err := gateway.ReadExtensionStatus(r.service.Dir, r.profile, install)
	switch {
	case err != nil || report != nil && (report.Version != 1 || report.ClientID != gateway.ExtensionClient(d.Harness)):
		return sameChecks(finding("unavailable", "invalid_report", "extension_report", "inspect_in_harness"))
	case report == nil:
		return sameChecks(finding("unknown", "no_report", "extension_report", "inspect_in_harness"))
	}

	checks := sameChecks(finding("unavailable", "requires_running_harness", "harness", "inspect_in_harness"))
	if !report.SignedIn {
		checks.session = d.historical(report.UpdatedAt, "reported_signed_out")
		checks.catalog = finding("skipped", "no_signed_in_report", "extension_report", "")

		return checks
	}

	checks.session = d.historical(report.UpdatedAt, "reported_signed_in")

	models := report.Models
	switch {
	case models == nil:
		checks.catalog = finding("pending", "awaiting_catalog_report", "extension_report", "inspect_in_harness")
	case !models.OK:
		checks.catalog = d.historical(models.CheckedAt, "reported_catalog_failure")
	default:
		reason := "reported_models_listed"
		if models.Count == 0 {
			reason = "reported_empty_catalog"
		}

		checks.catalog = d.historical(models.CheckedAt, reason)
		if models.WorkspaceID != "" && checks.catalog.Age != nil && checks.session.Age != nil {
			checks.workspace = checks.catalog
			checks.workspace.Reason = "last_catalog_workspace"
			checks.workspace.Workspace = models.WorkspaceID
		}
	}

	return checks
}

func (d *doctorReport) connections(
	r *gatewayRun,
	session *gateway.Session,
	install *gateway.Install,
	provider, probe bool,
) {
	ctx := r.cmd.Context()

	if probe {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
	}

	cli := finding("skipped", "probe_not_requested", "accounts", "probe")

	var products []accountapi.MeProduct
	if probe {
		cli, products = probeAccounts(ctx, r, session)
	}

	var checks gatewayChecks

	switch {
	case !provider:
		checks = sameChecks(doctorModels(d.Harness, finding("not_applicable", "no_installer", "cli", "")))
	case pluginProvider(d.Harness):
		checks = sameChecks(finding("unavailable", "requires_running_harness", "harness", "inspect_in_harness"))
	case install == nil:
		checks = sameChecks(finding("skipped", "configuration_unconfirmed", "manifest", ""))
	case install.Auth == gateway.AuthLogin && install.SignIn == gateway.SignInHarness:
		if d.Harness == "codex" {
			checks = sameChecks(finding("unavailable", "requires_running_harness", "harness", "inspect_in_harness"))
		} else {
			checks = d.extensionChecks(r, install)
		}
	case install.Auth == gateway.AuthKey || install.Auth == gateway.AuthLogin && install.SignIn == gateway.SignInHep:
		checks = doctorGateway(ctx, r, session, install, probe)
	default:
		checks = sameChecks(finding("unavailable", "unknown_auth_mode", "manifest", "review_configuration"))
	}

	// A switch rotates the sign-in ID. Do not attach delayed responses to
	// the new selection, even if it has the same name or workspace ID.
	if probe && session != nil {
		latest, _, err := r.service.LoadSession(r.profile)
		if err != nil || latest == nil || latest.ID != session.ID || latest.Workspace != session.Workspace {
			cli = finding("stale", "session_changed", "credential_store", "probe")
			products = nil

			if install != nil && install.SignIn == gateway.SignInHep {
				checks = sameChecks(cli)
			}
		}
	}

	d.add("cli.workspace", cli)

	for _, id := range []string{"gateway", "hepm", "registry", "brain"} {
		if !provider && (id == "gateway" ||
			id == "registry" && !registry.Supports(registry.KindSkill, d.Harness)) {
			continue
		}

		check := finding("unknown", "product_not_reported", "accounts", "")
		if cli.State != "ok" {
			check = finding("skipped", "workspace_unverified", "accounts", "")
		}

		for _, product := range products {
			if catalogAudiences[product.Product] == id {
				check = finding("ok", "enabled", "accounts", "")
				if !product.Active {
					check = finding("failed", "product_disabled", "accounts", "review_workspace_products")
				}

				break
			}
		}

		d.add("cli.product."+id, check)
	}

	d.add("gateway.session", checks.session)
	d.add("gateway.workspace", checks.workspace)
	d.add("gateway.catalog", checks.catalog)

	if provider {
		comparison := finding("unknown", "insufficient_evidence", "comparison", "")
		if cli.State == "ok" && checks.workspace.State == "ok" {
			comparison = finding("ok", "match", "comparison", "")
			if cli.Workspace != checks.workspace.Workspace {
				comparison = finding("failed", "workspace_mismatch", "comparison", "review_gateway_workspace")
			}
		}

		d.add("gateway.comparison", comparison)
	}
}

func probeAccounts(ctx context.Context, r *gatewayRun, session *gateway.Session) (doctorCheck, []accountapi.MeProduct) {
	if session == nil {
		return finding("skipped", "no_cli_session", "credential_store", ""), nil
	}

	cached, err := r.service.Cached(r.profile, gateway.AudienceAccounts, session.ID)
	if err != nil || cached == nil || cached.Access.Token == "" {
		return finding("unavailable", "no_cached_access", "credential_store", ""), nil
	}

	client, err := accountapi.NewPerson(
		accountapi.PersonConfig{BaseURL: r.profile.AccountsAPI, HTTPClient: r.service.HTTP},
	)
	if err != nil {
		return finding("unavailable", "invalid_origin", "accounts", ""), nil
	}

	workspaces, err := client.Workspaces(ctx, cached.Access.Token)
	if err != nil {
		var status int
		if refusal, ok := errors.AsType[*accountapi.Error](err); ok {
			status = refusal.Status
		}

		return probeFailure(ctx, status, "accounts"), nil
	}

	var current *accountapi.MeWorkspace

	for i := range workspaces {
		if workspaces[i].Current {
			if current != nil {
				return finding("unknown", "ambiguous_workspace", "accounts", ""), nil
			}

			current = &workspaces[i]
		}
	}

	if current == nil || current.WorkspaceID == uuid.Nil ||
		!strings.EqualFold(current.WorkspaceID.String(), session.Workspace) {
		return finding("unknown", "workspace_unconfirmed", "accounts", "review_cli_workspace"), nil
	}

	check := finding("ok", "authenticated", "accounts", "")
	check.Workspace = current.WorkspaceID.String()

	return check, current.Products
}

func probeFailure(ctx context.Context, status int, source string) doctorCheck {
	switch {
	case ctx.Err() != nil:
		return finding("unavailable", "probe_timeout", source, "probe")
	case status == http.StatusUnauthorized:
		return finding("failed", "credential_refused", source, "check_credentials")
	case status == http.StatusForbidden:
		return finding("failed", "permission_denied", source, "review_permissions")
	case status == http.StatusOK:
		return finding("unknown", "workspace_unconfirmed", source, "")
	case unsupportedRoute(status):
		// The service predates this check: retrying cannot help.
		return finding("unavailable", "unsupported_by_service", source, "")
	default:
		return finding("unavailable", "service_unreachable", source, "probe")
	}
}

// unsupportedRoute is a service answer meaning it has no such route yet.
func unsupportedRoute(status int) bool {
	return status == http.StatusNotFound || status == http.StatusMethodNotAllowed ||
		status == http.StatusNotImplemented
}

func doctorGateway(
	ctx context.Context,
	r *gatewayRun,
	session *gateway.Session,
	install *gateway.Install,
	probe bool,
) gatewayChecks {
	checks := sameChecks(finding("skipped", "probe_not_requested", "gateway", "probe"))

	var token string

	if install.Auth == gateway.AuthKey {
		key, _, err := r.loadKey()
		switch {
		case errors.Is(err, credentials.ErrNotFound):
			return sameChecks(finding("failed", "missing_key", "credential_store", "check_credentials"))
		case err != nil:
			return sameChecks(finding("unavailable", "credential_unreadable", "credential_store", "check_credentials"))
		case !gateway.ScopedKeyShape(key):
			return sameChecks(finding("failed", "invalid_key", "credential_store", "check_credentials"))
		case install.Harness == openCode && gateway.OpenCodeKeyStale(install, r.credentialsDir(), r.profile, key):
			return sameChecks(finding("stale", "key_file_changed", "settings", "review_configuration"))
		}

		checks.session = finding("ok", "key_present", "credential_store", "")
		if !probe {
			return checks
		}

		token = string(key)
	} else {
		if session == nil {
			return sameChecks(finding("skipped", "no_cli_session", "credential_store", ""))
		}

		checks.session = finding("ok", "uses_cli_session", "credential_store", "")
		if !probe {
			return checks
		}

		cached, err := r.service.Cached(r.profile, gateway.AudienceGateway, session.ID)
		if err != nil || cached == nil || cached.Access.Token == "" {
			return sameChecks(finding("unavailable", "no_cached_access", "credential_store", ""))
		}

		token = cached.Access.Token
	}

	authenticated := finding("ok", "authenticated", "gateway", "")

	workspace, status, err := r.service.WorkspaceIdentity(ctx, r.profile, install.Auth, token)
	switch {
	case err == nil && status == http.StatusOK && workspace != uuid.Nil:
		checks.session = authenticated
		checks.workspace = authenticated
		checks.workspace.Workspace = workspace.String()
	case ctx.Err() == nil && unsupportedRoute(status):
		// A Gateway without the identity route still lists the catalog.
		checks.workspace = probeFailure(ctx, status, "gateway")
	default:
		return sameChecks(probeFailure(ctx, status, "gateway"))
	}

	models, _, err := gateway.FetchModels(ctx, r.service.HTTP, r.profile, []byte(token), install.Harness)
	switch {
	case gateway.IsCredentialRefused(err):
		// The identity route may not have checked the credential: this did.
		checks.session = probeFailure(ctx, http.StatusUnauthorized, "gateway")
		checks.catalog = checks.session
	case exit.CodeOf(err) == exit.Auth:
		checks.catalog = finding("failed", "catalog_refused", "gateway", "review_permissions")
	case err != nil:
		checks.catalog = probeFailure(ctx, 0, "gateway")
	case len(models) == 0:
		checks.catalog = finding("ok", "empty", "gateway", "")
		checks.session = authenticated
	default:
		checks.catalog = finding("ok", "models_listed", "gateway", "")
		checks.session = authenticated
	}

	if install.Auth == gateway.AuthKey {
		latest, _, err := r.loadKey()
		if err != nil || string(latest) != token {
			return sameChecks(finding("stale", "key_changed", "credential_store", "probe"))
		}
	}

	return checks
}
