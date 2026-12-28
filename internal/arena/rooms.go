package arena

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"time"

	"github.com/bytedance/sonic"
)

// RoomList names the rooms the person can join in one Accounts workspace.
type RoomList struct {
	Workspace string   `json:"workspace"`
	Rooms     []string `json:"rooms"`
}

// Rooms lists active public rooms and the person's active private rooms.
func (c Client) Rooms(ctx context.Context, accessToken string) (RoomList, error) {
	var list RoomList

	err := c.call(ctx, http.MethodGet, "/api/hep/rooms", accessToken, nil, &list)

	return list, err
}

// PullRequest names a GitHub pull request: github.com/<owner>/<repo> and its number.
type PullRequest struct {
	Repository string `json:"repository"`
	Number     int    `json:"number"`
}

// Approval is what a room's card shows about a hepos Approvals proposal. Arena
// builds the card's link itself.
type Approval struct {
	SubmittedAt  time.Time     `json:"submittedAt"`
	Room         string        `json:"room,omitempty"`
	ProposalID   string        `json:"proposalId"`
	Revision     string        `json:"revision"`
	Title        string        `json:"title"`
	Verdict      string        `json:"verdict"`
	SubmittedBy  string        `json:"submittedBy,omitempty"`
	PullRequests []PullRequest `json:"pullRequests,omitempty"`
	Options      []string      `json:"options,omitempty"`
	Approvals    int           `json:"approvals"`
	Required     int           `json:"required"`
}

// Posted is the room a message went to.
type Posted struct {
	Room string `json:"room"`
	URL  string `json:"url"`
}

// Webhook lets an app post to one room.
type Webhook struct {
	CreatedAt time.Time `json:"createdAt"`
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Room      string    `json:"channelName"`
}

// NewWebhook is a webhook with its URL, which is a credential that Arena shows
// only this once.
type NewWebhook struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// ShareApproval posts a proposal's card to a room, with the design's
// screenshot when there is one (a PNG).
func (c Client) ShareApproval(
	ctx context.Context, accessToken string, approval Approval, screenshot []byte,
) (Posted, error) {
	const path = "/api/hep/approvals"

	var posted Posted

	if screenshot == nil {
		err := c.call(ctx, http.MethodPost, path, accessToken, approval, &posted)

		return posted, err
	}

	fields, err := sonic.ConfigStd.Marshal(approval)
	if err != nil {
		return posted, fmt.Errorf("encode a request for Arena: %w", err)
	}

	var body bytes.Buffer

	form := multipart.NewWriter(&body)
	err = form.WriteField("approval", string(fields))

	file, fileErr := form.CreateFormFile("screenshot", "design.png")
	if err = errors.Join(err, fileErr); err != nil {
		return posted, fmt.Errorf("encode a request for Arena: %w", err)
	}

	_, err = file.Write(screenshot)
	if err = errors.Join(err, form.Close()); err != nil {
		return posted, fmt.Errorf("encode a request for Arena: %w", err)
	}

	data, err := c.send(ctx, http.MethodPost, path, accessToken, "", form.FormDataContentType(), body.Bytes())
	if err != nil {
		return posted, err
	}

	if err = sonic.ConfigStd.Unmarshal(data, &posted); err != nil {
		return posted, fmt.Errorf("read Arena's answer: %w", err)
	}

	return posted, nil
}

// Webhooks lists the workspace's webhooks that the person can manage.
func (c Client) Webhooks(ctx context.Context, accessToken string) ([]Webhook, error) {
	var answer struct {
		Webhooks []Webhook `json:"webhooks"`
	}

	err := c.call(ctx, http.MethodGet, "/api/hep/webhooks", accessToken, nil, &answer)

	return answer.Webhooks, err
}

// CreateWebhook makes a webhook that posts to room as name.
func (c Client) CreateWebhook(ctx context.Context, accessToken, room, name string) (NewWebhook, error) {
	var made struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}

	err := c.call(
		ctx,
		http.MethodPost,
		"/api/hep/webhooks",
		accessToken,
		map[string]string{"room": room, "name": name},
		&made,
	)

	return NewWebhook{ID: made.ID, URL: c.Origin + made.Path}, err
}

// DeleteWebhook ends a webhook: its URL stops working.
func (c Client) DeleteWebhook(ctx context.Context, accessToken, id string) error {
	_, err := c.do(ctx, http.MethodDelete, "/api/hep/webhooks/"+url.PathEscape(id), accessToken, "", nil)

	return err
}

func (c Client) call(ctx context.Context, method, path, accessToken string, body, answer any) error {
	var encoded []byte

	if body != nil {
		var err error
		if encoded, err = sonic.ConfigStd.Marshal(body); err != nil {
			return fmt.Errorf("encode a request for Arena: %w", err)
		}
	}

	data, err := c.do(ctx, method, path, accessToken, "", encoded)
	if err != nil {
		return err
	}

	if err = sonic.ConfigStd.Unmarshal(data, answer); err != nil {
		return fmt.Errorf("read Arena's answer: %w", err)
	}

	return nil
}
