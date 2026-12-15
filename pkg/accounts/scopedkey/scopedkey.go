// Package scopedkey describes the public shape of scoped workspace keys and
// the grant IDs clients may safely display in permission errors.
package scopedkey

const (
	// Prefix starts every scoped workspace key.
	Prefix = "hep_"
	// Length includes the prefix and 88 unpadded base64url characters.
	Length = len(Prefix) + 88
)

// Grant identifies a permission named in a grant_required response.
type Grant struct {
	ID string
}

// Lookup recognizes Accounts grant IDs, not whether a key can hold them.
// Unknown response text must not be shown to the user.
func Lookup(id string) (Grant, bool) {
	switch id {
	case "gateway.read", "gateway.read_requests", "gateway.execute", "gateway.write_models",
		"gateway.write_guardrails", "gateway.write_quotas", "gateway.write_budgets", "gateway.write_byok",
		"gateway.write_settings",
		"mcp.read", "mcp.execute", "mcp.enable",
		"registry.read", "registry.install", "registry.read_activity", "registry.write_policies", "registry.write_overrides",
		"todo.read", "todo.write_tasks", "todo.write_projects", "todo.claim_tasks", "todo.write_workflows", "todo.write_webhooks",
		"approvals.read", "approvals.write", "approvals.approve", "approvals.archive", "approvals.write_policies",
		"approvals.write_groups", "approvals.write_github",
		"content.read", "content.write_documents", "content.write_memory", "content.write_collections",
		"content.write_sources", "content.write_models", "content.read_activity", "content.retry_scans",
		"accounts.read", "accounts.create_workspace", "accounts.write_workspace", "accounts.write_products",
		"review.read", "review.write",
		"publish.read", "publish.write", "publish.restore", "publish.unpublish", "publish.write_handle",
		"flows.read", "flows.write", "flows.run", "flows.promote", "flows.write_triggers", "flows.write_secrets",
		"flows.write_credentials",
		"brain.read", "brain.write":
		return Grant{ID: id}, true
	default:
		return Grant{}, false
	}
}
