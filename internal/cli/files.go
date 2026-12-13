package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/render"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// Attach uploads a file with its local SHA-256 so the server can check it.
func Attach(ctx context.Context, r *cmdenv.Run, a AttachArgs) (cmdenv.Outcome, error) {
	src, label := stdinOf(r), a.File
	if a.File == "-" {
		if a.Name == nil {
			return cmdenv.Done, cmdenv.Failf("a file from standard input needs a name: myllra attach CHANNEL - --name NAME")
		}
		if isTerminal(r.Stdin) {
			return cmdenv.Done, cmdenv.Failf("no file: name one, or pipe it in, as in: cat notes.txt | myllra attach CHANNEL - --name notes.txt")
		}
		label = "standard input"
	} else {
		f, err := os.Open(a.File)
		if err != nil {
			return cmdenv.Done, cmdenv.Failf("could not read %s: %s", a.File, rustcompat.IOError(err))
		}
		defer f.Close()
		src = f
	}
	body, err := io.ReadAll(io.LimitReader(src, client.MaxFileBytes+1))
	if err != nil {
		return cmdenv.Done, cmdenv.Failf("could not read %s: %s", label, rustcompat.IOError(err))
	}
	if len(body) > client.MaxFileBytes {
		return cmdenv.Done, cmdenv.Failf("the file exceeds %s", render.Size(client.MaxFileBytes))
	}
	if len(body) == 0 {
		return cmdenv.Done, cmdenv.Failf("the file is empty")
	}
	name := filepath.Base(a.File)
	if a.Name != nil {
		name = *a.Name
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(body))
	c, err := AgentClient(r)
	if err != nil {
		return cmdenv.Done, err
	}
	reply, err := c.UploadFile(ctx, a.Channel, &api.UploadQuery{Name: name, SHA256: &sum}, body)
	return ShowReply(r, reply, err, func(v *api.AttachmentResponse) string { return render.Attached(&v.Attachment) })
}

// Files is myllra files.
func Files(ctx context.Context, r *cmdenv.Run, a FilesArgs) (cmdenv.Outcome, error) {
	c, err := AgentClient(r)
	if err != nil {
		return cmdenv.Done, err
	}
	reply, err := c.Files(ctx, a.Channel, &api.AttachmentsQuery{Before: a.Before, Limit: a.Limit})
	return ShowReply(r, reply, err, render.Files)
}

// File is myllra file get, info and rm.
func File(ctx context.Context, r *cmdenv.Run, a FileArgs) (cmdenv.Outcome, error) {
	c, err := AgentClient(r)
	if err != nil {
		return cmdenv.Done, err
	}
	switch a.Name {
	case "info":
		reply, err := c.FileInfo(ctx, a.ID)
		return ShowReply(r, reply, err, func(v *api.AttachmentResponse) string { return render.FileInfo(&v.Attachment) })
	case "rm":
		reply, err := c.RemoveFile(ctx, a.ID)
		return ShowReply(r, reply, err, func(v *api.AttachmentResponse) string {
			return fmt.Sprintf("removed file %d (%s)\n", v.Attachment.ID, render.CleanLine(v.Attachment.Name))
		})
	case "get":
		return getFile(ctx, r, c, a)
	}
	return cmdenv.Done, notACommand("file", a.Name)
}

// getFile downloads file a.ID and writes it: to -o, to standard output with -o -, or under its
// own name here, never over a file that is there. client.FileContent has checked its SHA-256.
func getFile(ctx context.Context, r *cmdenv.Run, c *client.Client, a FileArgs) (cmdenv.Outcome, error) {
	got, err := c.FileContent(ctx, a.ID)
	if err != nil {
		return cmdenv.Done, err
	}
	body := got.Body
	if deref(a.Output) == "-" {
		if _, err := r.Stdout.Write(body); err != nil {
			return cmdenv.Done, cmdenv.Failf("could not write to standard output: %v", err)
		}
		return cmdenv.Done, nil
	}
	path := LocalFileName(got.Name, a.ID)
	if a.Output != nil {
		path = *a.Output
	}
	err = saveDownload(path, a.Output != nil, bytes.NewReader(body))
	if a.Output == nil && errors.Is(err, fs.ErrExist) {
		return cmdenv.Done, cmdenv.Failf("%s is there already; give another path with -o PATH", path)
	}
	if err != nil {
		return cmdenv.Done, cmdenv.Failf("could not write %s: %s", path, rustcompat.IOError(err))
	}
	if r.JSON {
		return cmdenv.Done, r.EmitJSON(jsonx.Object(map[string]jsonx.Value{
			"id": jsonx.Int(a.ID), "path": jsonx.Str(path), "size": jsonx.Int(int64(len(body))), "sha256": jsonx.Str(got.SHA256),
		}).String())
	}
	return cmdenv.Done, r.Emit(fmt.Sprintf("saved file %d to %s (%s, SHA-256 checked)\n", a.ID, path, render.Size(int64(len(body)))))
}

// Only -o may replace a file. Write beside it so the old file stays
// intact until the private copy has been closed successfully.
func saveDownload(path string, replace bool, src io.Reader) error {
	var f *os.File
	var err error
	if replace {
		f, err = os.CreateTemp(filepath.Dir(path), ".myllra-*")
	} else {
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	}
	if err != nil {
		return err
	}
	if err = f.Chmod(0o600); err == nil {
		_, err = io.Copy(f, src)
	}
	err = errors.Join(err, f.Close())
	if err == nil && replace {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// LocalFileName is where myllra file get writes a file without -o: its name as the server gave
// it, with no path in it and nothing that hides, or file-ID when nothing is left.
func LocalFileName(name string, id int64) string {
	name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.TrimSpace(render.CleanLine(name))
	if name == "" || name == "/" || strings.HasPrefix(name, ".") {
		return "file-" + strconv.FormatInt(id, 10)
	}
	return name
}
