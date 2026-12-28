package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"
	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"

	"github.com/hepdevorg/hep-cli/internal/arena"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// arenaRooms are the commands that act in Arena as the signed-in person.
type arenaRooms struct {
	env         *Env
	environment string
	json        bool
}

func (a *arenaRooms) group(use, short string, commands ...*cobra.Command) *cobra.Command {
	group := &cobra.Command{
		Use: use, Short: short,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&a.environment, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")
	group.PersistentFlags().BoolVar(&a.json, "json", false, "Print JSON")
	group.AddCommand(commands...)

	return group
}

// call runs one request to Arena as the person.
func (a *arenaRooms) call(cmd *cobra.Command, request func(arena.Client, *gateway.Minted) error) error {
	run, err := newGatewayRun(a.env, cmd, a.environment)
	if err != nil {
		return err
	}

	client := *run.service.HTTP
	client.Timeout = arenaTimeout

	return asPerson(cmd.Context(), run, func(minted *gateway.Minted) error {
		return request(arena.Client{Origin: run.profile.Arena, HTTP: &client}, minted)
	})
}

func arenaRoomsCommand(env *Env) *cobra.Command {
	a := &arenaRooms{env: env}
	command := &cobra.Command{
		Use: "rooms", Short: "List the rooms you can join", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return a.listRooms(cmd) },
	}
	command.Flags().StringVar(&a.environment, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")
	command.Flags().BoolVar(&a.json, "json", false, "Print JSON")

	return command
}

func (a *arenaRooms) listRooms(cmd *cobra.Command) error {
	var list arena.RoomList

	if err := a.call(cmd, func(client arena.Client, minted *gateway.Minted) (err error) {
		list, err = client.Rooms(cmd.Context(), minted.Access.Token)
		if err != nil {
			return err
		}

		if list.Workspace != minted.Session.Workspace || list.Rooms == nil {
			return exit.New(exit.Blocked, "Arena did not return a room list for the selected workspace")
		}

		return nil
	}); err != nil {
		return err
	}

	if a.json {
		return printJSON(cmd, list)
	}

	var text strings.Builder
	for _, room := range list.Rooms {
		fmt.Fprintf(&text, "#%s\n", gateway.Clean(room, maxText))
	}

	if len(list.Rooms) == 0 {
		text.WriteString("No rooms available.\n")
	}

	_, err := fmt.Fprint(cmd.OutOrStdout(), text.String())

	return err
}

func arenaNotifyCommand(env *Env) *cobra.Command {
	a := &arenaRooms{env: env}

	var room string

	approval := &cobra.Command{
		Use:   "approval URL",
		Short: "Show a hepos Approvals proposal in a room",
		Long: "Post a card about a proposal to a room: its title, where its review stands and a button that opens it in " +
			"hepos Approvals, where people decide. URL is the review link that `hep approvals propose` prints.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return exit.New(exit.Usage, cmd.CommandPath()+" takes one proposal URL")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return a.notifyApproval(cmd, args[0], room) },
	}
	approval.Flags().StringVar(&room, "room", "", "Room to post to (default: the workspace's #all)")

	return a.group("notify", "Tell a room about something in hepos", approval)
}

func (a *arenaRooms) notifyApproval(cmd *cobra.Command, link, room string) error {
	run, err := newApprovalsRun(a.env, cmd, a.environment)
	if err != nil {
		return err
	}

	id, revision, err := proposalLink(link, run.profile)
	if err != nil {
		return err
	}

	approval, err := run.approvalCard(cmd.Context(), id, revision)
	if err != nil {
		return err
	}

	approval.Room = room

	screenshot, err := run.designScreenshot(cmd.Context(), id, approval.Revision)
	if err != nil {
		if _, err = fmt.Fprintf(cmd.ErrOrStderr(), "The card has no screenshot: %s\n",
			gateway.Clean(apiError(err).Error(), maxText)); err != nil {
			return err
		}
	}

	var posted arena.Posted

	if err = a.call(cmd, func(client arena.Client, minted *gateway.Minted) (err error) {
		posted, err = client.ShareApproval(cmd.Context(), minted.Access.Token, approval, screenshot)

		return err
	}); err != nil {
		return err
	}

	if a.json {
		return printJSON(cmd, posted)
	}

	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Posted to #%s: %s\n",
		gateway.Clean(posted.Room, maxText), gateway.Clean(posted.URL, maxText))

	return err
}

// proposalLink reads a console link to a proposal, or to one revision of it.
func proposalLink(link string, profile gateway.Profile) (id, revision string, err error) {
	parsed, err := url.Parse(link)
	if err != nil || parsed.Scheme+"://"+parsed.Host != profile.ApprovalsConsole {
		return "", "", exit.New(exit.Usage, "the URL must be a proposal at "+profile.ApprovalsConsole+
			" (--env chooses the environment)")
	}

	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")

	switch {
	case len(parts) == 2 && parts[0] == "proposals":
		return parts[1], "", checkProposalID(parts[1])
	case len(parts) == 4 && parts[0] == "proposals" && parts[2] == "revisions" && manifest.IsSHA256(parts[3]):
		return parts[1], parts[3], checkProposalID(parts[1])
	default:
		return "", "", exit.New(exit.Usage, "the URL is not a proposal's: copy it from the proposal's page")
	}
}

// approvalCard reads what a card shows. Without a revision it is the current one.
func (r *approvalsRun) approvalCard(ctx context.Context, id, revision string) (arena.Approval, error) {
	proposal, err := r.client.Proposal(ctx, id)
	if err != nil {
		return arena.Approval{}, apiError(err)
	}

	if revision == "" {
		revision = proposal.CurrentRevision
	}

	if !manifest.IsSHA256(revision) {
		return arena.Approval{}, errors.New("the proposal has no revision to review yet")
	}

	view, err := r.client.Revision(ctx, id, revision)
	if err != nil {
		return arena.Approval{}, apiError(err)
	}

	card := arena.Approval{
		ProposalID: id, Revision: revision, Title: proposal.Title, Verdict: view.Verdict, SubmittedAt: view.SubmittedAt,
		SubmittedBy: view.Submitter.OwnerName, Approvals: view.Tally.Approvals, Required: view.Policy.Required,
		PullRequests: make([]arena.PullRequest, 0, len(proposal.PullRequests)),
		Options:      make([]string, 0, len(view.Options)),
	}

	for _, pr := range proposal.PullRequests {
		card.PullRequests = append(card.PullRequests, arena.PullRequest(pr))
	}

	for i := range view.Options {
		card.Options = append(card.Options, view.Options[i].Label)
	}

	if card.Verdict == "" {
		card.Verdict = hepa.Pending
	}

	return card, nil
}

// designScreenshot is the capture that shows the proposed design best: desktop
// and light when there is one. With several options it is the first one's.
func (r *approvalsRun) designScreenshot(ctx context.Context, id, revision string) ([]byte, error) {
	views, err := r.client.Views(ctx, id, revision)
	if err != nil {
		return nil, err
	}

	best, rank := -1, -1

	for i := range views {
		if views[i].Role != manifest.RoleCapture || views[i].Side != "after" {
			continue
		}

		score := 0
		if views[i].Viewport == "desktop" {
			score += 2
		}

		if views[i].Theme == "light" {
			score++
		}

		if score > rank {
			best, rank = i, score
		}
	}

	if best < 0 {
		return nil, errors.New("the proposal has no capture of the design")
	}

	return r.client.Capture(ctx, views[best])
}

func arenaWebhookCommand(env *Env) *cobra.Command {
	a := &arenaRooms{env: env}

	var room, name string

	create := &cobra.Command{
		Use:   "create --name NAME [--room ROOM] > FILE",
		Short: "Make a URL that lets an app post to a room",
		Long: "Make a webhook URL for one room. It takes what a Slack incoming webhook takes, so an app that can post to " +
			"Slack can post to Arena. Whoever has the URL can post, and Arena shows it only once, so hep writes it to a " +
			"file or a pipe and never to a terminal.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return a.createWebhook(cmd, room, name) },
	}
	create.Flags().StringVar(&room, "room", "all", "Room the app posts to")
	create.Flags().StringVar(&name, "name", "", "Who its messages are from, such as Grafana")

	list := &cobra.Command{
		Use: "list", Short: "List the webhooks you can manage", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return a.listWebhooks(cmd) },
	}

	remove := &cobra.Command{
		Use:   "delete ID",
		Short: "Delete a webhook, so that its URL stops working",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return exit.New(exit.Usage, cmd.CommandPath()+" takes one webhook ID")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return a.deleteWebhook(cmd, args[0]) },
	}

	return a.group("webhook", "Let apps post to rooms, as they post to Slack", create, list, remove)
}

func (a *arenaRooms) createWebhook(cmd *cobra.Command, room, name string) error {
	if strings.TrimSpace(name) == "" {
		return exit.New(exit.Usage, "--name is required: it is who the app's messages are from")
	}

	if a.env.Terminal != nil && a.env.Terminal(cmd.OutOrStdout()) {
		return exit.New(
			exit.Blocked,
			"the webhook URL is a secret and is never printed to a terminal; add `> webhook-url.txt`",
		)
	}

	var made arena.NewWebhook

	if err := a.call(cmd, func(client arena.Client, minted *gateway.Minted) (err error) {
		made, err = client.CreateWebhook(cmd.Context(), minted.Access.Token, room, name)

		return err
	}); err != nil {
		return err
	}

	if a.json {
		return printJSON(cmd, made)
	}

	_, err := fmt.Fprintln(cmd.OutOrStdout(), made.URL)

	return err
}

func (a *arenaRooms) listWebhooks(cmd *cobra.Command) error {
	webhooks := []arena.Webhook{}

	if err := a.call(cmd, func(client arena.Client, minted *gateway.Minted) (err error) {
		webhooks, err = client.Webhooks(cmd.Context(), minted.Access.Token)

		return err
	}); err != nil {
		return err
	}

	if a.json {
		return printJSON(cmd, webhooks)
	}

	var text strings.Builder
	for i := range webhooks {
		fmt.Fprintf(&text, "%s  #%s  %s\n", gateway.Clean(webhooks[i].ID, 64),
			gateway.Clean(webhooks[i].Room, maxText), gateway.Clean(webhooks[i].Name, maxText))
	}

	if len(webhooks) == 0 {
		text.WriteString("No webhooks yet.\n")
	}

	_, err := fmt.Fprint(cmd.OutOrStdout(), text.String())

	return err
}

func (a *arenaRooms) deleteWebhook(cmd *cobra.Command, id string) error {
	if err := a.call(cmd, func(client arena.Client, minted *gateway.Minted) error {
		return client.DeleteWebhook(cmd.Context(), minted.Access.Token, id)
	}); err != nil {
		return err
	}

	if a.json {
		return printJSON(cmd, map[string]bool{"ok": true})
	}

	_, err := fmt.Fprintln(cmd.OutOrStdout(), "Deleted. Its URL no longer works.")

	return err
}
