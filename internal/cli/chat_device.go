package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

var chatDeviceName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9 _-]{0,62}[A-Za-z0-9])?$`)

type chatDeviceSeat struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	WorkspaceID string `json:"workspace_id"`
}

func (c *chatCommands) device() *cobra.Command {
	group := &cobra.Command{
		Use: "device", Short: "Manage this terminal's Chat device enrollment",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	var name string

	join := &cobra.Command{
		Use: "join", Short: "Join the selected workspace with a separate Chat device sign-in",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !chatDeviceName.MatchString(name) {
				return exit.New(
					exit.Usage,
					"provide --name with 1–64 ASCII letters or digits, allowing internal spaces, underscores and hyphens",
				)
			}

			return c.joinDevice(cmd, name)
		},
	}
	join.Flags().StringVar(&name, "name", "", "Device label (do not include secrets or paths)")
	group.AddCommand(join, &cobra.Command{
		Use: "status", Short: "Check whether this Chat device is admitted to the selected workspace",
		Args: noArgs, RunE: c.deviceStatus,
	}, &cobra.Command{
		Use: "disconnect", Short: "Revoke this Chat device and its Accounts sign-in",
		Args: noArgs, RunE: c.disconnectDevice,
	})

	return group
}

func (c *chatCommands) deviceRun(cmd *cobra.Command, requireWorkspace bool) (*chatRun, error) {
	r, err := c.newRun(cmd, requireWorkspace)
	if err != nil {
		return nil, err
	}

	r.profile = r.profile.ForChatDevice()
	r.device = true

	return r, nil
}

func (c *chatCommands) joinDevice(cmd *cobra.Command, name string) error {
	r, err := c.deviceRun(cmd, true)
	if err != nil {
		return err
	}

	body, err := sonic.ConfigStd.Marshal(struct {
		Name        string `json:"name"`
		WorkspaceID string `json:"workspace_id"`
	}{name, r.workspace})
	if err != nil {
		return err
	}

	var seat chatDeviceSeat

	joined, err := r.service.JoinChatDevice(cmd.Context(), r.profile, func(code gateway.DeviceCode) {
		fmt.Fprintf(cmd.ErrOrStderr(),
			"To join Chat (%s) as %q, select workspace %s in Accounts, open\n  %s\nand confirm the code %s. Waiting…\n",
			r.profile.Name, name, r.workspace, code.URL, code.UserCode)
	}, func(ctx context.Context, token string) (gateway.ChatDeviceBinding, error) {
		if err := r.request(ctx, token, http.MethodPost, "/devices", body, http.StatusOK, &seat); err != nil {
			return gateway.ChatDeviceBinding{}, err
		}

		if seat.WorkspaceID != r.workspace || seat.Name != name || !chatUUID.MatchString(seat.ID) {
			return gateway.ChatDeviceBinding{}, exit.New(
				exit.Auth,
				"Chat returned a different device or workspace; enrollment was not saved",
			)
		}

		return gateway.ChatDeviceBinding{ID: seat.ID, Name: name, WorkspaceID: r.workspace}, nil
	}, r.revokeDeviceSeat)
	if err != nil {
		return err
	}

	if joined.RevokeErr != nil {
		fmt.Fprintln(
			cmd.ErrOrStderr(),
			"hep: Accounts did not confirm cleaning up an earlier grant; disconnect retries it.",
		)
	}

	return printChatDevice(cmd, seat)
}

func (c *chatCommands) deviceStatus(cmd *cobra.Command, _ []string) error {
	r, err := c.deviceRun(cmd, true)
	if err != nil {
		return err
	}

	ctx := cmd.Context()

	session, _, err := r.service.LoadSession(r.profile)
	if err != nil {
		return err
	}

	if session == nil {
		return exit.New(exit.Auth, "no local Chat device enrollment; run `hep chat device join`")
	}

	if session.ChatDevice.WorkspaceID != r.workspace {
		return exit.New(exit.Auth, "the local Chat device does not match --workspace")
	}

	if session.ChatDevice.Revoked {
		return exit.New(exit.Auth, "the Chat device is revoked; finish `hep chat device disconnect`")
	}

	var rejected string
	for {
		minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceChatDevice, session.ID, rejected)
		if err != nil {
			return err
		}

		binding := minted.Session.ChatDevice
		if binding.Revoked {
			return exit.New(exit.Auth, "the Chat device is revoked; finish `hep chat device disconnect`")
		}

		var seat chatDeviceSeat

		token := minted.Access.Token

		err = r.request(ctx, token, http.MethodGet, "/devices/current", nil, http.StatusOK, &seat)
		if rejected == "" && errors.Is(err, gateway.ErrChatDeviceUnauthorized) {
			rejected = token
			continue
		}

		if err != nil {
			return err
		}

		if seat.WorkspaceID != r.workspace || seat.ID != binding.ID || seat.Name != binding.Name {
			return exit.New(exit.Auth, "Chat returned a different device or workspace")
		}

		return printChatDevice(cmd, seat)
	}
}

func (c *chatCommands) disconnectDevice(cmd *cobra.Command, _ []string) error {
	r, err := c.deviceRun(cmd, cmd.Flags().Changed("workspace"))
	if err != nil {
		return err
	}

	ctx := cmd.Context()

	disconnected, err := r.service.DisconnectChatDevice(ctx, r.profile, r.workspace, func(token, id string) error {
		return r.revokeDeviceSeat(ctx, token, id)
	})
	if err != nil {
		return exit.With(
			exit.CodeOf(err),
			fmt.Errorf(
				"disconnect incomplete; when Chat and Accounts are reachable, retry `hep chat device disconnect`: %w",
				err,
			),
		)
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Disconnected bool `json:"disconnected"`
		}{disconnected})
	}

	if disconnected {
		fmt.Fprintln(cmd.OutOrStdout(), "Revoked the Chat device and its Accounts sign-in.")
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "No local Chat device enrollment to disconnect.")
	}

	return nil
}

func (r *chatRun) revokeDeviceSeat(ctx context.Context, token, id string) error {
	if !chatUUID.MatchString(id) {
		return exit.New(exit.Auth, "the local Chat device ID is invalid; revoke it in Chat and Accounts")
	}

	return r.request(ctx, token, http.MethodDelete, "/devices/"+id, nil, http.StatusNoContent, nil)
}

func printChatDevice(cmd *cobra.Command, seat chatDeviceSeat) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, seat)
	}

	fmt.Fprintf(
		cmd.OutOrStdout(),
		"Chat device %s (%s) is joined to workspace %s.\n",
		seat.Name,
		seat.ID,
		seat.WorkspaceID,
	)

	return nil
}

func chatDeviceHTTPError(status int) error {
	switch status {
	case http.StatusUnauthorized:
		return gateway.ErrChatDeviceUnauthorized
	case http.StatusForbidden:
		return exit.New(exit.Auth, "Chat denied the device for the selected workspace; check the workspace in Accounts")
	case http.StatusNotFound:
		return exit.New(exit.NotFound, "the Chat device is missing or revoked")
	case http.StatusBadRequest:
		return exit.New(exit.Usage, "Chat rejected the device label or workspace")
	case http.StatusConflict:
		return exit.New(exit.Conflict, "Chat could not apply this device enrollment")
	default:
		return exit.With(exit.Failure, fmt.Errorf("chat device request returned HTTP %d", status))
	}
}
