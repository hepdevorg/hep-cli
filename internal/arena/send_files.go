package arena

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"time"

	"github.com/bytedance/sonic"
)

const (
	maxAttachments = 10
	maxAttachment  = 25 << 20
	// A full 250 MiB batch takes over four minutes at 1 MiB/s.
	attachmentUploadTimeout = 5 * time.Minute
)

// sendFiles uploads bytes only to Arena, and publishes the resulting IDs with
// the normal send operation so reply grants and held drafts still apply.
func (b *Bridge) sendFiles(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var args struct {
		Target    string   `json:"target"`
		Files     []string `json:"files"`
		SendDraft bool     `json:"sendDraft"`
	}
	if err := sonic.ConfigStd.Unmarshal(raw, &args); err != nil {
		return nil, fmt.Errorf("read the attachment request: %w", err)
	}

	if args.Target == "" || args.SendDraft || len(args.Files) == 0 || len(args.Files) > maxAttachments {
		return nil, &APIError{
			Message: "choose a target and one to ten files for a new message",
			Code:    "ATTACHMENT_INPUT",
		}
	}

	ids, err := b.uploadFiles(ctx, args.Target, args.Files)
	if err != nil {
		return nil, err
	}

	var message map[string]json.RawMessage
	if err := sonic.ConfigStd.Unmarshal(raw, &message); err != nil {
		return nil, fmt.Errorf("read the message: %w", err)
	}

	delete(message, "files")

	message["attachmentIds"], err = sonic.ConfigStd.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("encode attachment IDs: %w", err)
	}

	body, err := sonic.ConfigStd.Marshal(message)
	if err != nil {
		return nil, fmt.Errorf("encode the message: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return b.Client.agent(ctx, b.credentials(), http.MethodPost, "/agent-api/message/send", body)
}

func (b *Bridge) uploadFiles(ctx context.Context, target string, paths []string) ([]string, error) {
	var headers bytes.Buffer

	form := multipart.NewWriter(&headers)

	if err := form.WriteField("channel", target); err != nil {
		return nil, fmt.Errorf("encode upload target: %w", err)
	}

	var size int64

	// Keep just the multipart headers in memory; the files go straight to HTTP.
	parts := make([]io.Reader, 0, 2*len(paths)+1)

	for _, path := range paths {
		file, length, err := openAttachment(path)
		if err != nil {
			return nil, err
		}
		defer file.Close() //nolint:errcheck // Only read by HTTP.

		name := filepath.Base(path)

		contentType := mime.TypeByExtension(filepath.Ext(name))
		if contentType == "" {
			contentType = "application/octet-stream"
		}

		part := textproto.MIMEHeader{}
		part.Set("Content-Type", contentType)
		part.Set(
			"Content-Disposition",
			mime.FormatMediaType("form-data", map[string]string{"name": "files", "filename": name}),
		)

		if _, err := form.CreatePart(part); err != nil {
			return nil, fmt.Errorf("encode attachment headers: %w", err)
		}

		size += int64(headers.Len()) + length
		parts = append(parts, bytes.NewReader(bytes.Clone(headers.Bytes())), io.LimitReader(file, length))
		headers.Reset()
	}

	if err := form.Close(); err != nil {
		return nil, fmt.Errorf("finish attachment form: %w", err)
	}

	parts = append(parts, bytes.NewReader(headers.Bytes()))
	as := b.credentials()

	client := b.Client
	upload := *client.HTTP
	upload.Timeout = attachmentUploadTimeout
	client.HTTP = &upload

	data, err := client.sendBody(ctx, http.MethodPost, "/agent-api/attachment/upload", as.Token, as.ID,
		form.FormDataContentType(), io.MultiReader(parts...), size+int64(headers.Len()))
	if err != nil {
		return nil, err
	}

	var uploaded struct {
		Attachments []struct {
			ID string `json:"attachmentId"`
		} `json:"attachments"`
	}
	if sonic.ConfigStd.Unmarshal(data, &uploaded) != nil || len(uploaded.Attachments) != len(paths) {
		return nil, &APIError{
			Message: "Arena did not upload every file; no message was sent",
			Code:    "ATTACHMENT_UPLOAD",
		}
	}

	ids := make([]string, len(paths))

	for i, file := range uploaded.Attachments {
		if file.ID == "" {
			return nil, &APIError{
				Message: "Arena did not return an attachment ID; no message was sent",
				Code:    "ATTACHMENT_UPLOAD",
			}
		}

		ids[i] = file.ID
	}

	return ids, nil
}

func openAttachment(path string) (*os.File, int64, error) {
	if !filepath.IsAbs(path) {
		return nil, 0, &APIError{Message: "attachment paths must be absolute", Code: "ATTACHMENT_INPUT"}
	}

	info, err := os.Lstat(path)
	if err != nil {
		return nil, 0, fmt.Errorf("check attachment: %w", err)
	}

	if !info.Mode().IsRegular() || info.Size() > maxAttachment {
		return nil, 0, &APIError{
			Message: "each attachment must be a regular file of at most 25 MiB",
			Code:    "ATTACHMENT_INPUT",
		}
	}

	file, err := os.Open(path) //nolint:gosec // The owner authorized this local path for the target room.
	if err != nil {
		return nil, 0, fmt.Errorf("open attachment: %w", err)
	}

	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || info.Size() != opened.Size() {
		file.Close() //nolint:errcheck,gosec // The file was not read or written.

		return nil, 0, &APIError{Message: "the attachment changed while it was opened", Code: "ATTACHMENT_INPUT"}
	}

	return file, opened.Size(), nil
}
