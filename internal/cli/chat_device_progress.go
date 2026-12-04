package cli

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const chatProgressMaxText = 1000

type chatProgressReceipt struct {
	chatPost
	DeviceName string `json:"device_name"`
}

func (c *chatCommands) deviceProgress() *cobra.Command {
	var attachment, requestID string
	cmd := &cobra.Command{
		Use:   "progress CHANNEL THREAD --attachment UUID --request-id UUID",
		Short: "Share a short progress note from stdin with the attached Chat thread",
		Long:  "Type or supply only the plain-text progress note you want to share on stdin. It will be visible in the attached Chat thread. Do not include secrets, paths, or transcripts.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 2 {
				return exit.New(exit.Usage, "provide only the channel and thread root UUIDs; supply the note on stdin")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&attachment, "attachment", "", "Confirmed session attachment UUID (required)")
	cmd.Flags().StringVar(&requestID, "request-id", "", "Client-generated UUID; reuse for the same note and attachment when retrying (required)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		channel, root := strings.ToLower(args[0]), strings.ToLower(args[1])
		attachmentID, id := strings.ToLower(attachment), strings.ToLower(requestID)
		if !chatProgressUUID(channel) || !chatProgressUUID(root) {
			return exit.New(exit.Usage, "provide the channel and thread root UUIDs")
		}
		if !chatProgressUUID(attachmentID) {
			return exit.New(exit.Usage, "provide --attachment UUID")
		}
		if !chatProgressUUID(id) {
			return exit.New(exit.Usage, "provide --request-id with a nonzero UUID")
		}
		if !chatProgressUUID(strings.ToLower(c.workspace)) {
			return exit.New(exit.Usage, "select a workspace explicitly with --workspace UUID")
		}

		if !jsonOutput(cmd) {
			fmt.Fprintln(cmd.ErrOrStderr(), "The note from stdin will be shared in the attached Chat thread. Enter only the text to share, then end input (EOF).")
		}
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), chatProgressMaxText*utf8.UTFMax+1))
		if err != nil {
			return exit.New(exit.Failure, "could not read the progress note from stdin")
		}
		text := string(data)
		if !validChatProgressText(text) {
			return exit.New(exit.Usage, "provide 1–1000 characters of nonblank UTF-8 plain text on stdin (no control characters except tab and newline)")
		}
		body, err := sonic.ConfigStd.Marshal(struct {
			Body      string `json:"body"`
			RequestID string `json:"request_id"`
		}{text, id})
		if err != nil {
			return err
		}

		path := chatDeviceChannelsPath + "/" + channel + "/threads/" + root + "/attachments/" + attachmentID + "/progress"
		var receipt chatProgressReceipt
		err = c.withDevice(cmd, func(r *chatRun, token string, _ chatDeviceSeat) error {
			return r.request(cmd.Context(), token, http.MethodPost, path, body, http.StatusCreated, &receipt)
		})
		if err != nil {
			if code := exit.CodeOf(err); code == exit.Failure || code == exit.Interrupted {
				return &chatPostRetry{err: err, requestID: requestID, progress: true}
			}
			return err
		}
		_, dateErr := time.Parse(time.RFC3339Nano, receipt.CreatedAt)
		if !chatProgressUUID(receipt.ID) || receipt.ID == root || receipt.Body != text ||
			!chatDeviceName.MatchString(receipt.DeviceName) || strings.TrimSpace(receipt.AuthorLogin) == "" || dateErr != nil {
			return &chatPostRetry{
				err: exit.New(exit.Failure, "Chat returned no valid progress receipt"), requestID: requestID, progress: true,
			}
		}

		// Let a broken stdout pipe return EPIPE so the request ID can be reported on stderr.
		pipe := make(chan os.Signal, 1)
		signal.Notify(pipe, syscall.SIGPIPE)
		defer signal.Stop(pipe)
		if jsonOutput(cmd) {
			err = printJSON(cmd, struct {
				chatProgressReceipt
				RequestID string `json:"request_id"`
			}{receipt, id})
		} else {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Shared progress %s as %s (request %s).\n", receipt.ID, receipt.DeviceName, id)
		}
		if err != nil {
			return &chatPostRetry{
				err:       exit.New(exit.Failure, "Chat progress was committed, but the receipt could not be written to stdout"),
				requestID: requestID,
				progress:  true,
			}
		}
		return nil
	}
	return cmd
}

func chatProgressUUID(id string) bool {
	return chatUUID.MatchString(id) && id != "00000000-0000-0000-0000-000000000000"
}

func validChatProgressText(text string) bool {
	if strings.TrimSpace(text) == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > chatProgressMaxText {
		return false
	}
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}
