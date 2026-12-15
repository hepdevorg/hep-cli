package cli

import (
	"context"
	"strings"

	"github.com/spf13/cobra"

	client "github.com/hepdevorg/hep-cli/pkg/todo"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (t todoCommands) notifications() *cobra.Command {
	group := &cobra.Command{
		Use:   "notifications",
		Short: "Read or change your Todo email preferences",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return exit.New(exit.Usage, "unknown notification command; run `hep todo notifications --help`")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.AddCommand(&cobra.Command{
		Use:   "get",
		Short: "Show your stored and effective email preferences in this workspace",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.notificationRequest(cmd, (*client.Client).NotificationPreferences)
		},
	}, t.setNotifications())

	return group
}

func (t todoCommands) setNotifications() *cobra.Command {
	var digest, urgent, zone string

	cmd := &cobra.Command{
		Use:   "set --digest VALUE --urgent VALUE --timezone AREA/CITY",
		Short: "Replace all your Todo email preferences in this workspace",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in, err := notificationInput(digest, urgent, zone)
			if err != nil {
				return err
			}

			return t.notificationRequest(
				cmd,
				func(c *client.Client, ctx context.Context) (client.NotificationPreferences, error) {
					return c.PutNotificationPreferences(ctx, in)
				},
			)
		},
	}
	cmd.Flags().StringVar(&digest, "digest", "", "inherit, hourly, every_4_hours, daily, or off")
	cmd.Flags().StringVar(&urgent, "urgent", "", "inherit, on, or off")
	cmd.Flags().StringVar(&zone, "timezone", "", "IANA time zone (for example America/Sao_Paulo or UTC)")

	return cmd
}

func notificationInput(digest, urgent, zone string) (client.PutNotificationPreferences, error) {
	if strings.TrimSpace(zone) == "" {
		return client.PutNotificationPreferences{}, exit.New(
			exit.Usage,
			"--timezone must name an IANA time zone or UTC",
		)
	}

	in := client.PutNotificationPreferences{Timezone: &zone}

	if digest != "inherit" {
		cadence := client.NotificationCadence(digest)
		switch cadence {
		case client.NotificationHourly,
			client.NotificationEvery4Hours,
			client.NotificationDaily,
			client.NotificationOff:
			in.DigestCadence = &cadence
		default:
			return client.PutNotificationPreferences{}, exit.New(
				exit.Usage,
				"--digest must be inherit, hourly, every_4_hours, daily, or off",
			)
		}
	}

	switch urgent {
	case "inherit":
	case "on", "off":
		value := urgent == "on"
		in.UrgentPing = &value
	default:
		return client.PutNotificationPreferences{}, exit.New(exit.Usage, "--urgent must be inherit, on, or off")
	}

	return in, nil
}

func (t todoCommands) notificationRequest(
	cmd *cobra.Command,
	call func(*client.Client, context.Context) (client.NotificationPreferences, error),
) error {
	c, auth, err := todoPersonClient(t.env, cmd, *t.envName)
	if err != nil {
		return err
	}

	out, err := call(c, cmd.Context())
	if err != nil {
		return todoError(err, auth)
	}

	return printTodo(cmd, out)
}
