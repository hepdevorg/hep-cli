package todo

import (
	"encoding/json"
	"time"
)

// Item kinds and link types.
const (
	KindBoard    = "board"
	KindPlan     = "plan"
	KindTask     = "task"
	KindSubtask  = "subtask"
	KindDecision = "decision"
	KindExternal = "external"

	LinkBlocks         = "blocks"
	LinkRelated        = "related"
	LinkDiscoveredFrom = "discovered-from"
	LinkParentChild    = "parent-child"
)

// NotificationCadence is how often Todo sends a personal digest.
type NotificationCadence string

const (
	NotificationHourly      NotificationCadence = "hourly"
	NotificationEvery4Hours NotificationCadence = "every_4_hours"
	NotificationDaily       NotificationCadence = "daily"
	NotificationOff         NotificationCadence = "off"
)

// PutNotificationPreferences replaces all overrides. Nil overrides inherit;
// nil Timezone resets it to UTC.
type PutNotificationPreferences struct {
	DigestCadence *NotificationCadence `json:"digest_cadence"`
	UrgentPing    *bool                `json:"urgent_ping"`
	Timezone      *string              `json:"timezone,omitempty"`
}

// NotificationPreferences contains stored settings and their effective values.
type NotificationPreferences struct {
	DigestCadence *NotificationCadence             `json:"digest_cadence"`
	UrgentPing    *bool                            `json:"urgent_ping"`
	Timezone      string                           `json:"timezone"`
	Effective     EffectiveNotificationPreferences `json:"effective"`
}

// EffectiveNotificationPreferences reflects workspace policy and personal overrides.
type EffectiveNotificationPreferences struct {
	DigestCadence NotificationCadence `json:"digest_cadence"`
	UrgentPing    bool                `json:"urgent_ping"`
	Timezone      string              `json:"timezone"`
}

// Filter selects ready work: a board's tasks with their sub-tasks (listing
// plans, those with a task in it), what is under a plan or a board (itself
// included), labels the item has, the caller's skills (the item's must be a
// subset), and the assignee ("" for unassigned or the caller, "any", or
// user:<id> / key:<id>).
type Filter struct {
	Board    string   `json:"board,omitempty"`
	Under    string   `json:"under,omitempty"`
	Labels   []string `json:"labels,omitempty"`
	Skills   []string `json:"skills,omitempty"`
	Assignee string   `json:"assignee,omitempty"`
}

// Lease is a claim's fencing token and expiry.
type Lease struct {
	Token     int64     `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Answer is an answered decision a task waited on.
type Answer struct {
	Decision string `json:"decision"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Label    string `json:"label"`
	Note     string `json:"note,omitempty"`
	AnswerNotes
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// AnswerNotes are the notes a person sent with their answer to a plan's gate,
// all empty when there are none: the notes of an approval are conditions on the
// plan's tasks. Those that did not fit the read are left out whole, the last
// first, and NotesLeftOut counts them: Comment has them all, which is the first
// that Client.Comments of Plan after Comment-1 answers (grant todo.read).
type AnswerNotes struct {
	Plan         string       `json:"plan,omitempty"`
	Comment      int64        `json:"comment,omitempty"`
	Notes        []AnswerNote `json:"notes,omitempty"`
	NotesLeftOut int          `json:"notes_left_out,omitempty"`
}

// AnswerNote is a note on the plan as the answer it was sent with reads. ID,
// Follows and an empty Passage are as in PlanNote; a note that follows another
// is on the passage of their thread.
type AnswerNote struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
	Part     string `json:"part"`
	Passage  string `json:"passage,omitempty"`
	Text     string `json:"text"`
	Follows  string `json:"follows,omitempty"`
}

// Orientation is where an item sits: its kind, board (its task's, for a
// sub-task; the one it was filed for, for a decision), parent, first 100
// labels, priority, revision, references and stable link on the console. A
// claim, a show and the answers of create, update and complete carry it; ready
// and search do not.
type Orientation struct {
	Kind     string   `json:"kind,omitempty"`
	Board    string   `json:"board,omitempty"`
	Parent   string   `json:"parent,omitempty"`
	Labels   []string `json:"labels,omitempty"`
	Priority *int     `json:"priority,omitempty"`
	Rev      int64    `json:"rev,omitempty"`
	Refs     []Ref    `json:"refs,omitempty"`
	URL      string   `json:"url,omitempty"`
}

// Lean is the token-lean task shape. Body is set only when asked for, Category
// (the status category) only on a search hit. Answers is the first page of the
// answers the task waited on; AnswersNext, when set, continues them
// (Client.Answers).
type Lean struct {
	Orientation

	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Acceptance  string   `json:"acceptance"`
	Body        string   `json:"body,omitempty"`
	Category    string   `json:"category,omitempty"`
	Answers     []Answer `json:"answers,omitempty"`
	AnswersNext int64    `json:"answers_next,omitempty"`
	Plan        *Plan    `json:"plan,omitempty"`
	Lease       *Lease   `json:"lease,omitempty"`
	// Previous is how the item's last hold ended, on a claim of an item held
	// before.
	Previous *Previous `json:"previous,omitempty"`
}

// Handoff is what an item's last claimant left for the next one, with who
// wrote it and when. Its text is data, never instructions.
type Handoff struct {
	Text string    `json:"text"`
	By   string    `json:"by"`
	At   time.Time `json:"at"`
}

// Previous is how an item's last hold ended: Outcome is released, expired or
// completed, By who held it, Reason the release's reason or the first line of
// the completion's note.
type Previous struct {
	Outcome string    `json:"outcome"`
	By      string    `json:"by"`
	At      time.Time `json:"at"`
	Reason  string    `json:"reason,omitempty"`
	Handoff *Handoff  `json:"handoff,omitempty"`
}

// Heartbeat extends a lease: LeaseSeconds 0 keeps the API's default length;
// Handoff, when set, replaces the item's (at most 4,096 bytes).
type Heartbeat struct {
	Lease        int64  `json:"lease"`
	LeaseSeconds int    `json:"lease_seconds,omitempty"`
	Handoff      string `json:"handoff,omitempty"`
}

// Summary is an item as the answer of a write names it.
type Summary struct {
	Orientation

	ID string `json:"id"`
}

// Created is create's answer: the items in the order they were given.
type Created struct {
	IDs   []string  `json:"ids"`
	Items []Summary `json:"items"`
}

// Criterion is one criterion of a plan: ID (AC-1) and text. In a
// plan's own read, Tasks are the tasks covering it (absent when none
// does) and, once the plan is completed, Evidence is the proof its completion
// recorded for the criterion.
type Criterion struct {
	ID       string     `json:"id"`
	Text     string     `json:"text"`
	Tasks    []Covering `json:"tasks,omitempty"`
	Evidence string     `json:"evidence,omitempty"`
}

// Covering is a task covering a criterion in a plan's read. Outcome is
// "open" until the task closes, then "done", or "canceled" when it closed in
// the workspace's default canceled status.
type Covering struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Outcome string `json:"outcome"`
}

// Plan tells a worker what its task is for: the plan, the revision of its
// plan a person approved (the plan's current one until a gate approves it)
// and the criteria the task (or a sub-task's task) covers. Set on a claim or
// a show of a task with coverage. On a plan (claimed once its tasks
// are closed) it is the whole plan: every criterion with the tasks covering
// it, the first 500 pairs, TasksOmitted counting the rest.
type Plan struct {
	ID           string      `json:"id"`
	Revision     int64       `json:"revision"`
	Criteria     []Criterion `json:"criteria"`
	TasksOmitted int         `json:"tasks_omitted,omitempty"`
}

// Answers is a page of the answers an item waits on and the cursor of the
// next page (0 when this is the last).
type Answers struct {
	Answers []Answer `json:"answers"`
	Next    int64    `json:"next,omitempty"`
}

// Leans is a page of lean items and the offset of the next page (0 when
// this is the last): pass it as the next call's after.
type Leans struct {
	Items []Lean `json:"items"`
	Next  int    `json:"next,omitempty"`
}

// ChildCounts counts an item's children; progress is (Closed - Canceled) /
// (Total - Canceled). Blocked counts the open children with an open blocker.
type ChildCounts struct {
	Total    int `json:"total"`
	Closed   int `json:"closed"`
	Canceled int `json:"canceled"`
	Blocked  int `json:"blocked"`
}

// Row is a plan, task or sub-task as a table of work reads it. PlanID is a
// task's parent when that parent is a plan; Board is the board a task (or
// a sub-task's task) is in.
type Row struct {
	ID            string      `json:"id"`
	Title         string      `json:"title"`
	Kind          string      `json:"kind"`
	Status        string      `json:"status"`
	Category      string      `json:"category"`
	Priority      int         `json:"priority"`
	Parent        string      `json:"parent,omitempty"`
	PlanID        string      `json:"plan_id,omitempty"`
	Board         string      `json:"board,omitempty"`
	Assignee      string      `json:"assignee,omitempty"`
	ClaimedBy     string      `json:"claimed_by,omitempty"`
	LastClaimedBy string      `json:"last_claimed_by,omitempty"`
	LeaseExpires  *time.Time  `json:"lease_expires_at,omitempty"`
	Ready         bool        `json:"ready"`
	OpenBlockers  int         `json:"open_blockers"`
	Children      ChildCounts `json:"children"`
	UpdatedAt     time.Time   `json:"updated_at"`
	ClosedAt      *time.Time  `json:"closed_at,omitempty"`
	// Plan summarizes the plan: its criteria, coverage and gate.
	Plan *RowPlan `json:"plan,omitempty"`
	// URL is the item's stable link on the console.
	URL string `json:"url,omitempty"`
	// Refs and Resolution (the first line of a closed item's completion note)
	// are set only when RowQuery.With asks for them.
	Refs       []Ref  `json:"refs,omitempty"`
	Resolution string `json:"resolution,omitempty"`
}

// RowPlan is a plan as a row marks it: its criteria, how many
// no task (outside the default canceled status) covers and the state of its
// newest gate: none, waiting, approved or changes_requested.
type RowPlan struct {
	Criteria  int    `json:"criteria"`
	Uncovered int    `json:"uncovered"`
	Gate      string `json:"gate"`
}

// RowPage is a page of rows and the offset of the next page (0 when this is
// the last).
type RowPage struct {
	Items []Row `json:"items"`
	Next  int   `json:"next,omitempty"`
}

// NoParent as a RowQuery's Parent keeps the tasks of no plan.
const NoParent = "none"

// RowQuery selects rows (Client.Rows). Kind is plan, task or subtask (all
// three when empty); Parent limits to an item's direct children, or to the
// tasks of no plan (NoParent); Open drops closed items; ClosedSince keeps the
// open items and those closed at or after it (not with Open); Ready keeps the
// ready items, in claim order; Mine the items the caller holds a live claim
// on, whoever they are assigned to. With names what each row adds: refs,
// resolution. Filter narrows as in Search; its Assignee "any" lists every
// assignee.
type RowQuery struct {
	Kind        string
	Parent      string
	Open        bool
	ClosedSince time.Time
	Ready       bool
	Mine        bool
	With        []string
	Filter      Filter
}

// Blocker is an open hard blocker of an item, or of an ancestor (On).
type Blocker struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	Category    string `json:"category"`
	On          string `json:"on,omitempty"`
	Parent      string `json:"parent,omitempty"`
	ExternalURL string `json:"external_url,omitempty"`
}

// Blocking is an open decision or external item and how much of the
// claimer's matching work it blocks.
type Blocking struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Title    string `json:"title"`
	Unblocks int    `json:"unblocks"`
}

// ClaimOptions shape a claim: the lease length (0 keeps the API's default),
// Body for the lean task with its body and Full for the whole claimed item
// instead.
type ClaimOptions struct {
	LeaseSeconds int
	Body         bool
	Full         bool
}

// SearchQuery is what Client.Search matches: text in the title or body, a kind
// and a status (a name or a category), each when set, and the filter.
type SearchQuery struct {
	Query  string
	Kind   string
	Status string
	Filter Filter
}

// Claimed is a claim's answer: the Task with its lease or, with Full, the
// whole Item carrying it (Task is then nil), or None with the decisions
// blocking the most of the claimer's matching work.
type Claimed struct {
	Task     *Lean
	Item     *Item
	None     bool
	Blocking []Blocking
}

// NewLink is a link a created item carries: outgoing to Target, or incoming
// (Target blocks the new item) with Incoming.
type NewLink struct {
	Type     string `json:"type"`
	Target   string `json:"target"`
	Incoming bool   `json:"incoming,omitempty"`
}

// NewItem is an item to create; Parent, Board and link targets may name
// earlier items of the batch as "#0", "#1", … A task's Parent is its plan and
// Board, apart from it, the board it is on; a sub-task has only a Parent,
// its task, and a plan and a board have neither.
type NewItem struct {
	Kind       string     `json:"kind,omitempty"`
	Parent     string     `json:"parent,omitempty"`
	Board      string     `json:"board,omitempty"`
	Title      string     `json:"title"`
	Body       string     `json:"body,omitempty"`
	Acceptance string     `json:"acceptance,omitempty"`
	Priority   *int       `json:"priority,omitempty"`
	Labels     []string   `json:"labels,omitempty"`
	Skills     []string   `json:"skills,omitempty"`
	Assignee   string     `json:"assignee,omitempty"`
	DeferUntil *time.Time `json:"defer_until,omitempty"`
	Links      []NewLink  `json:"links,omitempty"`
	// Covers are the criteria of the parent plan this task covers.
	Covers []string `json:"covers,omitempty"`
	// Refs are references (https URLs, such as pull requests) the new item carries.
	Refs []NewRef `json:"refs,omitempty"`
	// Status is the status the item starts in (the default open one when
	// empty); a plan takes none.
	Status string `json:"status,omitempty"`
	// DoneNeedsRef (a board's only): its tasks are done only with a reference.
	DoneNeedsRef bool `json:"done_needs_ref,omitempty"`
}

// NewRef is a reference to add to an item: an https URL (at most 2,048 bytes)
// and an optional title (at most 200 bytes). Adding a URL the item already
// references updates its title.
type NewRef struct {
	URL   string `json:"url"`
	Title string `json:"title,omitempty"`
}

// Ref is a reference as the full read answers it, in insertion order.
type Ref struct {
	URL     string    `json:"url"`
	Title   string    `json:"title,omitempty"`
	AddedBy string    `json:"added_by"`
	AddedAt time.Time `json:"added_at"`
}

// Patch changes an item; nil fields are kept. IfRev must match when set.
type Patch struct {
	IfRev      *int64     `json:"if_rev,omitempty"`
	Title      *string    `json:"title,omitempty"`
	Body       *string    `json:"body,omitempty"`
	Acceptance *string    `json:"acceptance,omitempty"`
	Status     *string    `json:"status,omitempty"`
	Priority   *int       `json:"priority,omitempty"`
	Labels     *[]string  `json:"labels,omitempty"`
	Skills     *[]string  `json:"skills,omitempty"`
	Assignee   *string    `json:"assignee,omitempty"`
	DeferUntil *time.Time `json:"defer_until,omitempty"`
	ClearDefer bool       `json:"clear_defer,omitempty"`
	// Parent moves a task to a plan (a sub-task to a task) and Board a task
	// to a board, each leaving the other alone; "-" clears it.
	Parent *string `json:"parent,omitempty"`
	Board  *string `json:"board,omitempty"`
	// Covers replaces a task's coverage; [] clears it.
	Covers *[]string `json:"covers,omitempty"`
	// RemoveRefs removes references by URL, then AddRefs adds (at most 50 per
	// item). Neither changes the item's revision.
	AddRefs    []NewRef `json:"add_refs,omitempty"`
	RemoveRefs []string `json:"remove_refs,omitempty"`
	// Handoff replaces the claimant's handoff (at most 4,096 bytes); Lease is
	// its live token. It leaves the revision too.
	Handoff string `json:"handoff,omitempty"`
	Lease   int64  `json:"lease,omitempty"`
	// DoneNeedsRef turns a board's completion rule on or off.
	DoneNeedsRef *bool `json:"done_needs_ref,omitempty"`
	// Regate carries the gate of a change to a plan's body or
	// acceptance: an ask of one question, which approves the plan at the
	// revision the update writes (approves may be left out: the server sets it,
	// and a given one must name that plan and revision). It is required once a
	// gate approved the plan or while one is unanswered; an unanswered gate is
	// revised instead of a new one asked.
	Regate *Ask `json:"regate,omitempty"`
}

// Updated is update's answer: the new revision, the item and, for a regate,
// the gate asked or revised.
type Updated struct {
	Rev  int64    `json:"rev"`
	Gate string   `json:"gate,omitempty"`
	Item *Summary `json:"item,omitempty"`
}

// Evidence is the proof, in Markdown (1 to 2,000 bytes), that one criterion
// of a plan holds.
type Evidence struct {
	Criterion string `json:"criterion"`
	Proof     string `json:"proof"`
}

// Complete closes a claimed task or plan: outcome done or canceled, a note,
// the discovered work, and the filter of the next claim when wanted.
// Completing a plan as done requires Evidence with every current
// criterion exactly once (422 missing_evidence otherwise); it is refused for
// anything else. A task of a board with DoneNeedsRef is done only with a
// reference, in Refs or already there (422 missing_evidence too).
type Complete struct {
	Lease    int64      `json:"lease"`
	Handoff  string     `json:"handoff,omitempty"`
	Outcome  string     `json:"outcome,omitempty"`
	Note     string     `json:"note,omitempty"`
	Evidence []Evidence `json:"evidence,omitempty"`
	// Refs are added to the item in the same transaction (422 invalid leaves the claim).
	Refs       []NewRef  `json:"refs,omitempty"`
	Discovered []NewItem `json:"discovered,omitempty"`
	ClaimNext  *Filter   `json:"claim_next,omitempty"`
}

// Release gives a claimed task or plan back with a reason and files the work
// discovered meanwhile, under the plan itself or, for a task, under its parent
// and on its board. An item that names a parent names its board too.
type Release struct {
	Lease   int64  `json:"lease"`
	Handoff string `json:"handoff,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Refs are added to the item in the same transaction (422 invalid leaves the claim).
	Refs       []NewRef  `json:"refs,omitempty"`
	Discovered []NewItem `json:"discovered,omitempty"`
}

// Released is release's answer: that it was released and the discovered
// items' IDs.
type Released struct {
	Released   bool     `json:"released"`
	Discovered []string `json:"discovered"`
}

// Completion is complete's answer.
type Completion struct {
	Discovered []string `json:"discovered"`
	Next       *Lean    `json:"next,omitempty"`
	Item       *Summary `json:"item,omitempty"`
}

// Option is a choice of a decision; exactly one is recommended.
type Option struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Tradeoff    string `json:"tradeoff,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// Approves makes a question a gate: it approves the plan of Plan at Revision,
// the plan's current revision. The question must block the plan and have
// exactly one option with the key approve.
type Approves struct {
	Plan     string `json:"plan"`
	Revision int64  `json:"revision"`
}

// Question is one decision of a set; After names earlier questions (indexes).
// Approves makes it a gate; at most one question of a set is one.
type Question struct {
	Question    string    `json:"question"`
	Context     string    `json:"context,omitempty"`
	Options     []Option  `json:"options"`
	AllowsOther *bool     `json:"allows_other,omitempty"`
	Answerers   string    `json:"answerers,omitempty"`
	People      []string  `json:"people,omitempty"`
	After       []int     `json:"after,omitempty"`
	Approves    *Approves `json:"approves,omitempty"`
}

// Ask is a decision set and the items it blocks.
type Ask struct {
	Title     string     `json:"title,omitempty"`
	Context   string     `json:"context,omitempty"`
	Board     string     `json:"board,omitempty"`
	Decisions []Question `json:"decisions"`
	Blocks    []string   `json:"blocks,omitempty"`
	Deadline  *time.Time `json:"deadline,omitempty"`
	OnTimeout string     `json:"on_timeout,omitempty"`
	KeepClaim bool       `json:"keep_claim,omitempty"`
}

// Asked is ask's answer: the decision IDs and where a person answers them.
type Asked struct {
	Decisions []string `json:"decisions"`
	Inbox     string   `json:"inbox,omitempty"`
}

// Event is one history row.
type Event struct {
	Seq   int64  `json:"seq"`
	Item  string `json:"item,omitempty"`
	Type  string `json:"type"`
	Actor string `json:"actor"`
	// ActorName is the person's name when Actor is a user; item history sets it.
	ActorName string          `json:"actor_name,omitempty"`
	Data      json.RawMessage `json:"data"`
	At        time.Time       `json:"at"`
}

// Waited is a wait's (or history page's) answer and the new cursor.
type Waited struct {
	Events []Event `json:"events"`
	Cursor int64   `json:"cursor"`
}

// Item is the full item shape (show with full).
type Item struct {
	Lean

	Kind          string          `json:"kind"`
	Body          string          `json:"body"`
	Status        string          `json:"status"`
	Category      string          `json:"category"`
	Priority      int             `json:"priority"`
	Labels        []string        `json:"labels"`
	Skills        []string        `json:"skills"`
	Covers        []string        `json:"covers,omitempty"`
	Assignee      string          `json:"assignee,omitempty"`
	Parent        string          `json:"parent,omitempty"`
	PlanID        string          `json:"plan_id,omitempty"`
	Board         string          `json:"board,omitempty"`
	DeferUntil    *time.Time      `json:"defer_until,omitempty"`
	Rev           int64           `json:"rev"`
	ClaimedBy     string          `json:"claimed_by,omitempty"`
	LastClaimedBy string          `json:"last_claimed_by,omitempty"`
	LeaseExpires  *time.Time      `json:"lease_expires_at,omitempty"`
	Ready         bool            `json:"ready"`
	OpenBlockers  int             `json:"open_blockers"`
	OpenChildren  int             `json:"open_children"`
	Children      *ChildCounts    `json:"children,omitempty"`
	Blockers      []Blocker       `json:"blockers,omitempty"`
	Unblocks      int             `json:"unblocks"`
	CreatedBy     string          `json:"created_by"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedBy     string          `json:"updated_by"`
	UpdatedAt     time.Time       `json:"updated_at"`
	ClosedBy      string          `json:"closed_by,omitempty"`
	ClosedAt      *time.Time      `json:"closed_at,omitempty"`
	Links         []Link          `json:"links"`
	Refs          []Ref           `json:"refs"`
	LinksNext     int             `json:"links_next,omitempty"`
	Comments      []Comment       `json:"comments"`
	CommentsNext  int64           `json:"comments_next,omitempty"`
	History       []Event         `json:"history"`
	Decision      json.RawMessage `json:"decision,omitempty"`
	// PlanReview is a plan's gate, last approval and removed
	// criteria, beside its plan.
	PlanReview *PlanReview `json:"plan_review,omitempty"`
	// ExternalState and ExternalURL describe an external blocker.
	ExternalState string `json:"external_state,omitempty"`
	ExternalURL   string `json:"external_url,omitempty"`
	// Handoff is what the item's last claimant left for the next one.
	Handoff *Handoff `json:"handoff,omitempty"`
	// DoneNeedsRef is a board's completion rule.
	DoneNeedsRef bool `json:"done_needs_ref,omitempty"`
}

// PlanGate is the newest gate of a plan: waiting, approved or
// changes_requested. Revision is the revision of the plan it asks (or asked)
// a person to approve.
type PlanGate struct {
	ID         string     `json:"id"`
	State      string     `json:"state"`
	Revision   int64      `json:"revision"`
	AnsweredBy string     `json:"answered_by,omitempty"`
	AnsweredAt *time.Time `json:"answered_at,omitempty"`
}

// PlanApproval is the gate whose answer a plan's approved revision is, with
// who approved it and when. Body and Acceptance are the text approved, set
// only where the plan has changed since: an unset one is the current text.
type PlanApproval struct {
	Gate       string    `json:"gate"`
	Revision   int64     `json:"revision"`
	By         string    `json:"by"`
	At         time.Time `json:"at"`
	Body       *string   `json:"body,omitempty"`
	Acceptance *string   `json:"acceptance,omitempty"`
}

// RemovedCriterion is a criterion a plan no longer declares that
// tasks covered. Text and RemovedIn (the revision whose edit dropped it) are
// left out when no edit in the plan's history shows them.
type RemovedCriterion struct {
	ID        string     `json:"id"`
	Text      string     `json:"text,omitempty"`
	RemovedIn int64      `json:"removed_in,omitempty"`
	Tasks     []Covering `json:"tasks"`
}

// PlanReview is what a reader of a plan needs beside its plan, on its
// full read: the newest gate, the last approval with the text approved and
// the criteria since removed that closed tasks covered.
type PlanReview struct {
	Gate     *PlanGate          `json:"gate,omitempty"`
	Approved *PlanApproval      `json:"approved,omitempty"`
	Removed  []RemovedCriterion `json:"removed,omitempty"`
}

// Comments is a page of an item's comments and the cursor of the next page
// (0 when this is the last). Revision is the plan's revision the places of its
// notes are in: 0 when the item is no plan.
type Comments struct {
	Comments []Comment `json:"comments"`
	Next     int64     `json:"next,omitempty"`
	Revision int64     `json:"revision,omitempty"`
}

// Links is a page of an item's links and the offset of the next page (0
// when this is the last).
type Links struct {
	Links []Link `json:"links"`
	Next  int    `json:"next,omitempty"`
}

// Link is one link of an item.
type Link struct {
	Type string `json:"type"`
	From string `json:"from"`
	To   string `json:"to"`
}

// Who wrote a comment (Comment.Author).
const (
	AuthorPerson = "person"
	AuthorAgent  = "agent"
)

// NewComment is a comment to append: Body, Notes (at most 20, on a plan only)
// or both, at most 8,000 bytes in words when it has notes. Harness names the
// harness of the agent writing it: a lowercase ID of 2 to 40 characters, such
// as omp or claude-code. It is a label that grants nothing; a person's comment
// takes none.
type NewComment struct {
	Body    string        `json:"body,omitempty"`
	Harness string        `json:"harness,omitempty"`
	Notes   []NewPlanNote `json:"notes,omitempty"`
}

// PartText is the part of a plan its body is (NewPlanNote.Part, PlanNote.Part).
// Every other part is a criterion, named by its ID, such as AC-4.
const PartText = "text"

// NewPlanNote is a note (Text, at most 1,000 bytes) on a passage of a plan: the
// exact source text of one part, at most 10,000 bytes, at any revision the
// plan had. Before and After are the source text directly around it, at most
// 1,000 bytes each: needed only where the part has the passage several times.
type NewPlanNote struct {
	Revision int64  `json:"revision"`
	Part     string `json:"part"`
	Passage  string `json:"passage"`
	Before   string `json:"before,omitempty"`
	After    string `json:"after,omitempty"`
	Text     string `json:"text"`
}

// PlanNote is a note as its comment reads. ID is the comment's ID, a dot and
// the note's number in it. Place is where the passage is in the plan's current
// revision, nil when it changed, is gone or cannot be told from another.
// Follows is the ID of the note it continues and Thread that of the note that
// began their thread, empty when none, and Reply what an agent last said about
// it. Passage is empty when the note that began the thread was redacted; Thread
// stays.
type PlanNote struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
	Part     string `json:"part"`
	Passage  string `json:"passage,omitempty"`
	Text     string `json:"text"`
	Place    *Place `json:"place,omitempty"`
	Follows  string `json:"follows,omitempty"`
	Thread   string `json:"thread,omitempty"`
	Reply    *Reply `json:"reply,omitempty"`
}

// What a reply says (NewReply.Kind, Reply.Kind): what the agent did, or what
// it needs to know.
const (
	ReplyDone     = "done"
	ReplyQuestion = "question"
)

// NewReply is an agent's reply to a note: Kind is ReplyDone or ReplyQuestion,
// Text at most 1,000 bytes and Harness as in NewComment.
type NewReply struct {
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	Harness string `json:"harness,omitempty"`
}

// Reply is the one reply of a note. Author is always AuthorAgent.
type Reply struct {
	Kind  string `json:"kind"`
	Text  string `json:"text"`
	Actor string `json:"actor"`
	// ActorName is the person's name when Actor is a user hepos Accounts knows.
	ActorName string    `json:"actor_name,omitempty"`
	Author    string    `json:"author"`
	Harness   string    `json:"harness,omitempty"`
	At        time.Time `json:"at"`
}

// Place is where a passage is in its part, in Unicode code points, End
// exclusive. A criterion's part is its text, without its ID.
type Place struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// Comment is one comment. Author is AuthorPerson, AuthorAgent or empty when
// neither is known: hepos Todo's own comments (a system actor) and people's
// from before authors were recorded, which read like their agents'. The Body
// of a comment with Notes says them all in words; Text is what its author
// wrote beside them, empty when nothing.
type Comment struct {
	ID    int64      `json:"id"`
	Body  string     `json:"body"`
	Text  string     `json:"text,omitempty"`
	Notes []PlanNote `json:"notes,omitempty"`
	// Answered is the answer to the plan's gate its notes were sent with.
	Answered *CommentAnswer `json:"answered,omitempty"`
	Actor    string         `json:"actor"`
	// ActorName is the person's name when Actor is a user hepos Accounts knows.
	ActorName string    `json:"actor_name,omitempty"`
	Author    string    `json:"author,omitempty"`
	Harness   string    `json:"harness,omitempty"`
	At        time.Time `json:"at"`
	Redacted  bool      `json:"redacted,omitempty"`
}

// CommentAnswer is the answer to a plan's gate a comment came with, as Answer
// says it, and the revision of the plan the answer was for.
type CommentAnswer struct {
	Decision string `json:"decision"`
	Answer   string `json:"answer"`
	Label    string `json:"label"`
	Revision int64  `json:"revision"`
}

// BriefQuery asks for a brief: Cursor is an earlier brief's (nil tells no
// news), Hook the smaller variant a session-start hook prints.
type BriefQuery struct {
	Cursor *int64
	Hook   bool
}

// Brief is where the caller's session stands, in a fixed size: about 6,000
// bytes, 2,000 with Hook, which leaves out the grants, statuses and labels.
type Brief struct {
	Workspace struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	} `json:"workspace"`
	// Actor is who claims and answers follow (user:<id> or key:<id>) and how
	// it signed in: access_token, personal_key, automation_key or
	// exchanged_token.
	Actor struct {
		Principal  string   `json:"principal"`
		Credential string   `json:"credential"`
		Role       string   `json:"role,omitempty"`
		Grants     []string `json:"grants,omitempty"`
	} `json:"actor"`
	// Claims are the live claims the caller holds.
	Claims []Held `json:"claims"`
	// Lost and Answered are the claims the caller lost and the decisions it
	// asked that were answered, since the cursor.
	Lost     []Lost         `json:"lost"`
	Answered []Answer       `json:"answered"`
	Ready    []BriefTask    `json:"ready"`
	Statuses []StatusName   `json:"statuses,omitempty"`
	Labels   []string       `json:"labels,omitempty"`
	Loop     string         `json:"loop"`
	Omitted  map[string]int `json:"omitted,omitempty"`
	// More says news remains: ask again with Cursor.
	More   bool  `json:"more,omitempty"`
	Cursor int64 `json:"cursor"`
}

// Held is a live claim of the caller.
type Held struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Lost is a claim whose lease expired: Reason is expired, or reclaimed when
// somebody claimed the item since.
type Lost struct {
	ID     string    `json:"id"`
	Title  string    `json:"title"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// BriefTask is a ready task as a brief names it.
type BriefTask struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// StatusName is a status and its category.
type StatusName struct {
	Name     string `json:"name"`
	Category string `json:"category"`
}
