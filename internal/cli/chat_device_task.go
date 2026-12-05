package cli

import (
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

var (
	errChatNoTask      = errors.New("no approved Chat task")
	chatTaskRepository = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

func (c *chatCommands) deviceTask(action string) *cobra.Command {
	var attachment, device string

	hasTaskID := action != "claim"
	operands := " CHANNEL THREAD"
	wanted := 2

	if hasTaskID {
		operands += " TASK"
		wanted++
	}

	cmd := &cobra.Command{
		Use: action + "-task" + operands + " --attachment UUID --device-id UUID --json",
		Short: map[string]string{
			"claim":    "Claim an approved task for this exact local session attachment",
			"confirm":  "Confirm a claimed task still belongs to this exact active attachment",
			"complete": "Privately share only an authored task result from stdin",
			"abandon":  "Cancel this claimed task without sharing a result",
		}[action],
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != wanted {
				return exit.New(exit.Usage, "provide exact target IDs")
			}

			return nil
		},
	}
	cmd.Flags().StringVar(&attachment, "attachment", "", "Confirmed session attachment UUID (required)")
	cmd.Flags().StringVar(&device, "device-id", "", "Confirmed device ID from device status (required)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !jsonOutput(cmd) {
			return exit.New(exit.Usage, "provide exact target IDs and --json; supply any result on stdin")
		}

		workspace, channel, root := strings.ToLower(c.workspace), strings.ToLower(args[0]), strings.ToLower(args[1])

		attachmentID, deviceID := strings.ToLower(attachment), strings.ToLower(device)
		if !chatDeviceUUID(workspace) || !chatDeviceUUID(channel) || !chatDeviceUUID(root) ||
			!chatDeviceUUID(attachmentID) || !chatDeviceUUID(deviceID) {
			return exit.New(exit.Usage, "provide exact workspace, channel, thread, attachment, and device UUIDs")
		}

		path := chatDeviceChannelsPath + "/" + channel + "/threads/" + root + "/attachments/" + attachmentID + "/tasks"
		receipt := struct {
			WorkspaceID  string `json:"workspace_id"`
			ChannelID    string `json:"channel_id"`
			ThreadID     string `json:"thread_id"`
			AttachmentID string `json:"attachment_id"`
			DeviceID     string `json:"device_id"`
			ID           string `json:"id,omitempty"`
			Instruction  string `json:"instruction,omitempty"`
			Repository   string `json:"repository,omitempty"`
			State        string `json:"state"`
		}{WorkspaceID: workspace, ChannelID: channel, ThreadID: root, AttachmentID: attachmentID, DeviceID: deviceID}

		var body []byte

		if hasTaskID {
			receipt.ID = strings.ToLower(args[2])
			if !chatDeviceUUID(receipt.ID) {
				return exit.New(exit.Usage, "provide a task UUID")
			}
		}

		if action == "complete" {
			data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), chatProgressMaxText*utf8.UTFMax+1))
			if err != nil {
				return exit.New(exit.Failure, "could not read the task result from stdin")
			}

			text := string(data)
			if !validChatTaskText(text) {
				return exit.New(
					exit.Usage,
					"provide 1–1000 characters of nonblank UTF-8 plain text on stdin (no BOM or controls except tab and newline)",
				)
			}

			body, err = sonic.ConfigStd.Marshal(struct {
				Result string `json:"result"`
			}{text})
			if err != nil {
				return err
			}
		}

		err := c.withDevice(cmd, func(r *chatRun, token string, seat chatDeviceSeat) error {
			if r.workspace != workspace || !strings.EqualFold(seat.ID, deviceID) {
				return exit.New(exit.Auth, "the Chat device enrollment changed")
			}

			if hasTaskID {
				switch action {
				case "confirm":
					receipt.State = "confirmed"
				case "complete":
					receipt.State = "completed"
				case "abandon":
					receipt.State = "abandoned"
				}

				return r.request(
					cmd.Context(),
					token,
					http.MethodPost,
					path+"/"+receipt.ID+"/"+action,
					body,
					http.StatusNoContent,
					nil,
				)
			}

			var claimed struct {
				ID          string `json:"id"`
				Instruction string `json:"instruction"`
				Repository  string `json:"repository"`
			}

			err := r.requestWithOptionalBody(
				cmd.Context(),
				token,
				http.MethodPost,
				path+"/claim",
				nil,
				http.StatusOK,
				&claimed,
				true,
			)
			if errors.Is(err, errChatNoTask) {
				receipt.State = "empty"
				return nil
			}

			if err != nil {
				return err
			}

			if !chatDeviceUUID(claimed.ID) || !validChatTaskText(claimed.Instruction) ||
				len(claimed.Repository) > 256 || !chatTaskRepository.MatchString(claimed.Repository) {
				return exit.New(exit.Failure, "Chat returned an invalid task receipt")
			}

			receipt.State = "claimed"
			receipt.ID, receipt.Instruction, receipt.Repository = claimed.ID, claimed.Instruction, claimed.Repository

			return nil
		})
		if err != nil {
			return err
		}

		return printJSON(cmd, receipt)
	}

	return cmd
}

func validChatTaskText(text string) bool {
	return !strings.ContainsRune(text, '\ufeff') && validChatProgressText(text)
}
