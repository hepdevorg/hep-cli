package cli

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	chatDeviceSubscriptions = "/devices/current/subscriptions"
	chatEventTypes          = "/agent-subscriptions/event-types"
	chatMaxEventFilter      = 32
)

var chatEventType = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

type chatSubscription struct {
	ID     string `json:"id"`
	Device struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Active bool   `json:"active"`
	} `json:"device"`
	Target     string   `json:"target"`
	ChannelID  string   `json:"channel_id,omitempty"`
	RootID     string   `json:"root_id,omitempty"`
	EventTypes []string `json:"event_types,omitempty"`
	Origin     string   `json:"origin"`
	CreatedAt  string   `json:"created_at"`
}

type chatEventTypeItem struct {
	EventType   string `json:"event_type"`
	Label       string `json:"label"`
	ChannelWide bool   `json:"channel_wide"`
}

// validChatSubscription accepts only this seat's own subscription in a shape
// Chat can store: a thread names its root, a workspace no channel, and only
// repository or workspace subscriptions filter events.
func validChatSubscription(s *chatSubscription, binding gateway.ChatDeviceBinding) bool {
	_, err := time.Parse(time.RFC3339, s.CreatedAt)
	shape := s.Target == "thread" && chatDeviceUUID(s.ChannelID) && chatDeviceUUID(s.RootID) && s.EventTypes == nil ||
		s.Target == "channel" && chatDeviceUUID(s.ChannelID) && s.RootID == "" ||
		s.Target == "workspace" && s.ChannelID == "" && s.RootID == ""

	return err == nil && shape && chatDeviceUUID(s.ID) && s.Device.ID == binding.ID &&
		chatDeviceName.MatchString(s.Device.Name) && (s.Origin == "browser" || s.Origin == "device") &&
		validChatEventFilter(s.EventTypes)
}

func validChatEventFilter(types []string) bool {
	if types == nil {
		return true
	}

	return len(types) > 0 && len(types) <= chatMaxEventFilter &&
		!slices.ContainsFunc(types, func(t string) bool { return !chatEventType.MatchString(t) })
}

func (c *chatCommands) deviceSubscriptions(device *string) *cobra.Command {
	list := listDevicePage(c, chatDeviceSubscriptions, validChatSubscription)(device)
	list.Use, list.Short = "list", "List this device's own subscriptions"

	group := &cobra.Command{
		Use:    "subscriptions",
		Short:  "Subscribe this enrolled agent to Chat threads, repository channels and product channels",
		Hidden: true,
		RunE:   func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.AddCommand(list, c.addSubscription(device), c.removeSubscription(device), c.subscriptionEventTypes(device))

	return group
}

func (c *chatCommands) addSubscription(device *string) *cobra.Command {
	var (
		channel, root string
		events        []string
	)

	cmd := &cobra.Command{
		Use: "add", Short: "Subscribe this device to a thread, repository channel or product channel",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			channel, root = strings.ToLower(channel), strings.ToLower(root)
			if !chatDeviceUUID(channel) || root != "" && !chatDeviceUUID(root) {
				return exit.New(exit.Usage, "provide --channel-id, and any --root-id, as nonzero UUIDs")
			}

			target := "channel"
			if root != "" {
				target = "thread"
			}

			if cmd.Flags().Changed("event-type") && (target == "thread" || !validChatEventFilter(events)) {
				return exit.New(
					exit.Usage,
					"--event-type filters only a channel subscription, with 1–32 event types from `subscriptions event-types`",
				)
			}

			body, err := sonic.ConfigStd.Marshal(struct {
				Target     string   `json:"target"`
				ChannelID  string   `json:"channel_id"`
				RootID     string   `json:"root_id,omitempty"`
				EventTypes []string `json:"event_types,omitempty"`
			}{target, channel, root, events})
			if err != nil {
				return err
			}

			var created chatSubscription

			err = c.withDeviceSeat(cmd, *device,
				func(ctx context.Context, r *chatRun, token string, binding gateway.ChatDeviceBinding) error {
					created = chatSubscription{}

					err := r.request(
						ctx,
						token,
						http.MethodPost,
						chatDeviceSubscriptions,
						body,
						http.StatusOK,
						&created,
					)
					if err != nil {
						return err
					}

					if !validChatSubscription(&created, binding) || created.Target != target ||
						created.ChannelID != channel || created.RootID != root {
						return exit.New(exit.Failure, "Chat returned an invalid subscription")
					}

					return nil
				})
			if err != nil {
				return err
			}

			return printJSON(cmd, created)
		},
	}
	cmd.Flags().StringVar(&channel, "channel-id", "", "Channel UUID from `device channels`")
	cmd.Flags().StringVar(&root, "root-id", "", "Thread root UUID; subscribes to that thread only")
	cmd.Flags().StringSliceVar(&events, "event-type", nil, "Only this channel event type (repeatable)")

	return cmd
}

func (c *chatCommands) removeSubscription(device *string) *cobra.Command {
	var id string

	cmd := &cobra.Command{
		Use: "remove", Short: "Revoke a subscription this device created for itself", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id = strings.ToLower(id)
			if !chatDeviceUUID(id) {
				return exit.New(exit.Usage, "provide --subscription-id as a nonzero UUID from `subscriptions list`")
			}

			err := c.withDeviceSeat(cmd, *device,
				func(ctx context.Context, r *chatRun, token string, _ gateway.ChatDeviceBinding) error {
					return r.request(ctx, token, http.MethodDelete, chatDeviceSubscriptions+"/"+id, nil,
						http.StatusNoContent, nil)
				})
			if exit.CodeOf(err) == exit.NotFound {
				// Chat revokes from a seat only what that seat created; the
				// owner's browser manages the rest.
				return exit.New(exit.NotFound,
					"no subscription this device created has that ID; the owner manages the others in Chat")
			}

			if err != nil {
				return err
			}

			return printJSON(cmd, struct {
				Revoked        bool   `json:"revoked"`
				SubscriptionID string `json:"subscription_id"`
			}{true, id})
		},
	}
	cmd.Flags().
		StringVar(&id, "subscription-id", "", "ID of a subscription with origin device from `subscriptions list`")

	return cmd
}

func (c *chatCommands) subscriptionEventTypes(device *string) *cobra.Command {
	return &cobra.Command{
		Use: "event-types", Short: "List the event types a channel subscription can filter", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var page struct {
				Items []chatEventTypeItem `json:"items"`
			}

			err := c.withDeviceSeat(cmd, *device,
				func(ctx context.Context, r *chatRun, token string, _ gateway.ChatDeviceBinding) error {
					page.Items = nil

					return r.request(ctx, token, http.MethodGet, chatEventTypes, nil, http.StatusOK, &page)
				})
			if err != nil {
				return err
			}

			if page.Items == nil || slices.ContainsFunc(page.Items, func(t chatEventTypeItem) bool {
				return !chatEventType.MatchString(t.EventType) || t.Label == "" || len(t.Label) > 80 ||
					!validChatThreadText(t.Label)
			}) {
				return exit.New(exit.Failure, "Chat returned an invalid listing")
			}

			return printJSON(cmd, page)
		},
	}
}
