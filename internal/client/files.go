package client

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

// FileTimeout allows for large transfers over a slow connection.
const FileTimeout = 2 * time.Minute

// File is a download with a verified SHA-256 digest.
type File struct {
	// Name is the file's name from Content-Disposition; empty when the server gave none.
	Name   string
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

// FileContent gets and verifies the bytes from GET files/{id}/content.
func (c *Client) FileContent(ctx context.Context, fileID int64) (File, error) {
	var f File
	r := get("files", id(fileID), "content")
	r.file, r.timeout = &f, FileTimeout
	_, _, err := c.send(ctx, r)
	return f, err
}

// MaxFileBytes is the largest file a server can accept (SPEC.md, Attachments).
const MaxFileBytes = 100 << 20

func (f *File) read(resp *http.Response) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxFileBytes+1))
	if err != nil {
		return networkError(err, "")
	}
	if len(body) > MaxFileBytes {
		return &Error{Kind: ErrAnswer, Status: resp.StatusCode, Message: "the file exceeds 100 MiB"}
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(body))
	if sum != resp.Header.Get(api.FileSHA256Header) {
		return &Error{Kind: ErrAnswer, Status: resp.StatusCode, Message: "the file has a missing or mismatched SHA-256. Download it again"}
	}
	_, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	*f = File{Name: params["filename"], SHA256: sum, Body: body}
	return nil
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
