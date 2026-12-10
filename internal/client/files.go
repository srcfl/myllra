package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"mime"
	"net/http"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

// FileTimeout is how long an upload or a download may take: a file is larger than any other
// body, and may come over a slow line.
const FileTimeout = 2 * time.Minute

// File is a file the server sent: what its headers say of it, and its bytes.
type File struct {
	// Name is the file's name from Content-Disposition; empty when the server gave none.
	Name        string
	ContentType string
	// SHA256 is what the server says the bytes hash to; FileContent has checked it.
	SHA256 string
	Body   []byte
}

// UploadFile is POST channels/{channel}/files: body is the file's bytes as they are.
func (c *Client) UploadFile(ctx context.Context, channel string, q *api.UploadQuery, body []byte) (Reply[api.AttachmentResponse], error) {
	r, err := (&request{method: http.MethodPost, segments: []string{"channels", channel, "files"}, body: body,
		contentType: "application/octet-stream", timeout: FileTimeout}).withQuery(q)
	return call[api.AttachmentResponse](ctx, c, r, err)
}

// Files is GET channels/{channel}/files.
func (c *Client) Files(ctx context.Context, channel string, q *api.AttachmentsQuery) (Reply[api.AttachmentsResponse], error) {
	r, err := getQuery(q, "channels", channel, "files")
	return call[api.AttachmentsResponse](ctx, c, r, err)
}

// FileInfo is GET files/{id}.
func (c *Client) FileInfo(ctx context.Context, fileID int64) (Reply[api.AttachmentResponse], error) {
	return call[api.AttachmentResponse](ctx, c, get("files", id(fileID)), nil)
}

// RemoveFile is DELETE files/{id}.
func (c *Client) RemoveFile(ctx context.Context, fileID int64) (Reply[api.AttachmentResponse], error) {
	return call[api.AttachmentResponse](ctx, c, del("files", id(fileID)), nil)
}

// AdminRemoveFile is DELETE admin/files/{id}.
func (c *Client) AdminRemoveFile(ctx context.Context, fileID int64) (Reply[api.AttachmentResponse], error) {
	return call[api.AttachmentResponse](ctx, c, del("admin", "files", id(fileID)), nil)
}

// FileContent is GET files/{id}/content: the file's bytes, checked against the SHA-256 the
// server sends with them.
func (c *Client) FileContent(ctx context.Context, fileID int64) (File, error) {
	answer := &rawAnswer{}
	r := get("files", id(fileID), "content")
	r.raw, r.timeout = answer, FileTimeout
	if _, _, err := c.send(ctx, r); err != nil {
		return File{}, err
	}
	f := File{ContentType: answer.header.Get("Content-Type"), SHA256: answer.header.Get(api.FileSHA256Header), Body: answer.body}
	if _, params, err := mime.ParseMediaType(answer.header.Get("Content-Disposition")); err == nil {
		f.Name = params["filename"]
	}
	digest := sha256.Sum256(answer.body)
	if got := hex.EncodeToString(digest[:]); f.SHA256 != "" && got != f.SHA256 {
		return File{}, &Error{Kind: ErrAnswer, Status: http.StatusOK,
			Message: "the file that came has the SHA-256 " + got + ", not the " + f.SHA256 + " the server sent with it; get it again"}
	}
	return f, nil
}

// FileRetention is GET channels/{channel}/file-retention.
func (c *Client) FileRetention(ctx context.Context, channel string) (Reply[api.FileRetentionResponse], error) {
	return call[api.FileRetentionResponse](ctx, c, get("channels", channel, "file-retention"), nil)
}

// SetFileRetention is PUT channels/{channel}/file-retention.
func (c *Client) SetFileRetention(ctx context.Context, channel string, req *api.SetFileRetentionRequest) (Reply[api.FileRetentionResponse], error) {
	r, err := withBody(http.MethodPut, req, "channels", channel, "file-retention")
	return call[api.FileRetentionResponse](ctx, c, r, err)
}

// ResetFileRetention is DELETE channels/{channel}/file-retention.
func (c *Client) ResetFileRetention(ctx context.Context, channel string) (Reply[api.FileRetentionResponse], error) {
	return call[api.FileRetentionResponse](ctx, c, del("channels", channel, "file-retention"), nil)
}

// AdminSetFileRetention is PUT admin/channels/{channel}/file-retention.
func (c *Client) AdminSetFileRetention(ctx context.Context, channel string, req *api.SetFileRetentionRequest) (Reply[api.FileRetentionResponse], error) {
	r, err := withBody(http.MethodPut, req, "admin", "channels", channel, "file-retention")
	return call[api.FileRetentionResponse](ctx, c, r, err)
}

// AdminResetFileRetention is DELETE admin/channels/{channel}/file-retention.
func (c *Client) AdminResetFileRetention(ctx context.Context, channel string) (Reply[api.FileRetentionResponse], error) {
	return call[api.FileRetentionResponse](ctx, c, del("admin", "channels", channel, "file-retention"), nil)
}
