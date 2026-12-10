package httpapi

import (
	"context"
	"net/http"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/httpx"
)

// Attachments over REST. SPEC.md, "Attachments". An upload's body is the file's bytes as they
// are, so its route reads up to MYLLRA_ATTACHMENT_MAX_BYTES (route.upload) where every other
// route reads 64 KiB; a download is the bytes, sent as a file and never as a page.

// uploadFile is POST /api/v1/channels/{channel}/files?name=...[&sha256=...].
func uploadFile(s *surface, w http.ResponseWriter, r *http.Request) error {
	c, err := asAgent(s, r)
	if err != nil {
		return err
	}
	channel, err := pathText("channel")(r)
	if err != nil {
		return err
	}
	q, err := query[api.UploadQuery](r)
	if err != nil {
		return err
	}
	body, err := httpx.ReadUpload(r, s.svc.AttachmentMaxBytes())
	if err != nil {
		return err
	}
	f, err := s.svc.UploadAttachment(r.Context(), c, channel, q, body)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, api.AttachmentResponse{Attachment: f})
	return nil
}

// downloadFile is GET /api/v1/files/{id}/content.
func downloadFile(s *surface, w http.ResponseWriter, r *http.Request) error {
	c, err := asAgent(s, r)
	if err != nil {
		return err
	}
	id, err := pathID("id")(r)
	if err != nil {
		return err
	}
	f, body, err := s.svc.AttachmentContent(r.Context(), c, id)
	if err != nil {
		return err
	}
	httpx.WriteFile(w, f.Name, f.ContentType, f.SHA256, body)
	return nil
}

// fileInfo is GET /api/v1/files/{id}.
func fileInfo(svc *core.Service, ctx context.Context, c *core.Caller, id int64) (api.AttachmentResponse, error) {
	f, err := svc.Attachment(ctx, c, id)
	return api.AttachmentResponse{Attachment: f}, err
}

// removeFile is DELETE /api/v1/files/{id}.
func removeFile(svc *core.Service, ctx context.Context, c *core.Caller, id int64) (api.AttachmentResponse, error) {
	f, err := svc.RemoveAttachment(ctx, c, id)
	return api.AttachmentResponse{Attachment: f}, err
}

// adminRemoveFile is DELETE /api/v1/admin/files/{id}.
func adminRemoveFile(svc *core.Service, ctx context.Context, a core.Admin, id int64) (api.AttachmentResponse, error) {
	f, err := svc.AdminRemoveAttachment(ctx, a, id)
	return api.AttachmentResponse{Attachment: f}, err
}

// fileRetention is GET /api/v1/channels/{channel}/file-retention.
func fileRetention(svc *core.Service, ctx context.Context, c *core.Caller, channel string) (api.FileRetentionResponse, error) {
	r, err := svc.FileRetention(ctx, c, channel)
	return api.FileRetentionResponse{Retention: r}, err
}

// setFileRetention is PUT /api/v1/channels/{channel}/file-retention.
func setFileRetention(svc *core.Service, ctx context.Context, c *core.Caller, channel string, req api.SetFileRetentionRequest) (api.FileRetentionResponse, error) {
	r, err := svc.SetFileRetention(ctx, c, channel, req)
	return api.FileRetentionResponse{Retention: r}, err
}

// resetFileRetention is DELETE /api/v1/channels/{channel}/file-retention.
func resetFileRetention(svc *core.Service, ctx context.Context, c *core.Caller, channel string) (api.FileRetentionResponse, error) {
	r, err := svc.ResetFileRetention(ctx, c, channel)
	return api.FileRetentionResponse{Retention: r}, err
}

// adminSetFileRetention is PUT /api/v1/admin/channels/{channel}/file-retention.
func adminSetFileRetention(svc *core.Service, ctx context.Context, a core.Admin, channel string, req api.SetFileRetentionRequest) (api.FileRetentionResponse, error) {
	r, err := svc.AdminSetFileRetention(ctx, a, channel, &req.Days)
	return api.FileRetentionResponse{Retention: r}, err
}

// adminResetFileRetention is DELETE /api/v1/admin/channels/{channel}/file-retention.
func adminResetFileRetention(svc *core.Service, ctx context.Context, a core.Admin, channel string) (api.FileRetentionResponse, error) {
	r, err := svc.AdminSetFileRetention(ctx, a, channel, nil)
	return api.FileRetentionResponse{Retention: r}, err
}
