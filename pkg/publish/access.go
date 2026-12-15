package publish

import (
	"context"
	"net/http"
	"time"
)

// The Accesses of a Document: who may read it.
const (
	// AccessPublic: anyone with its address.
	AccessPublic = "public"
	// AccessWorkspace: every current Member of the Workspace.
	AccessWorkspace = "workspace"
	// AccessRestricted: its Viewers, its Creator and the Workspace's owners
	// and admins.
	AccessRestricted = "restricted"
)

// The problem codes of Access refusals (Problem.Code).
const (
	// CodeAccessRequired: the Publish creating a Document states no Access.
	CodeAccessRequired = "access_required"
	// CodeAccessOnExistingDocument: a later Publish states Access or Viewers.
	CodeAccessOnExistingDocument = "access_on_existing_document"
	// CodeViewerNotMember: Problem.Emails name no current Member.
	CodeViewerNotMember = "viewer_not_member"
	// CodeAccessChangeForbidden: only the Creator, an owner or admin, or an
	// automation key changes Access.
	CodeAccessChangeForbidden = "access_change_forbidden"
	// CodeAccessInvalid: an unknown Access, or Viewers not given exactly
	// for AccessRestricted.
	CodeAccessInvalid = "access_invalid"
)

// Person is a Member of the Workspace.
type Person struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Name   string `json:"name"`
}

// Viewer is a Member listed on a restricted Document.
type Viewer = Person

// ChangeActor is who changed an Access: Kind "person" (UserID, Email, Name)
// or "key" (KeyID and KeyKind, personal or automation).
type ChangeActor struct {
	Kind    string `json:"kind"`
	UserID  string `json:"user_id"`
	Email   string `json:"email"`
	Name    string `json:"name"`
	KeyID   string `json:"key_id"`
	KeyKind string `json:"key_kind"`
}

// DocumentAccess is a Document's Access, its current Viewers, its Creator
// (nil when an automation key created it) and its last change.
type DocumentAccess struct {
	Access    string      `json:"access"`
	Viewers   []Viewer    `json:"viewers"`
	Creator   *Person     `json:"creator"`
	ChangedAt time.Time   `json:"changed_at"`
	ChangedBy ChangeActor `json:"changed_by"`
}

// SetAccess replaces a Document's Access and Viewers (emails of current
// Members, exactly for AccessRestricted).
type SetAccess struct {
	Access  string   `json:"access"`
	Viewers []string `json:"viewers,omitempty"`
}

// DocumentAccess is who may read a Document.
func (c *Client) DocumentAccess(ctx context.Context, slug string) (DocumentAccess, error) {
	var v DocumentAccess

	return v, c.call(ctx, http.MethodGet, documentPath(slug)+"/access", nil, &v)
}

// SetDocumentAccess replaces a Document's Access and Viewers; only its
// Creator, a Workspace owner or admin, or an automation key may.
func (c *Client) SetDocumentAccess(ctx context.Context, slug string, set SetAccess) (DocumentAccess, error) {
	var v DocumentAccess

	return v, c.call(ctx, http.MethodPut, documentPath(slug)+"/access", set, &v)
}
