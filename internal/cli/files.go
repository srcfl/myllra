package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// Attachments on the command line: myllra attach, files and file. SPEC.md, "Attachments".

// Attach is myllra attach: uploads a file with the SHA-256 it has here, so the server refuses
// one that changed on the way.
func Attach(ctx context.Context, r *cmdenv.Run, a AttachArgs) (cmdenv.Outcome, error) {
	var body []byte
	var name string
	if a.File == "-" {
		if a.Name == nil {
			return cmdenv.Done, cmdenv.Failf("a file from standard input needs a name: myllra attach CHANNEL - --name NAME")
		}
		if isTerminal(r.Stdin) {
			return cmdenv.Done, cmdenv.Failf("no file: name one, or pipe it in, as in: cat notes.txt | myllra attach CHANNEL - --name notes.txt")
		}
		read, err := io.ReadAll(stdinOf(r))
		if err != nil {
			return cmdenv.Done, cmdenv.Failf("could not read standard input: %s", rustcompat.IOError(err))
		}
		body = read
	} else {
		read, err := os.ReadFile(a.File)
		if err != nil {
			return cmdenv.Done, cmdenv.Failf("could not read %s: %s", a.File, rustcompat.IOError(err))
		}
		body, name = read, filepath.Base(a.File)
	}
	if a.Name != nil {
		name = *a.Name
	}
	if len(body) == 0 {
		return cmdenv.Done, cmdenv.Failf("the file is empty")
	}
	digest := sha256.Sum256(body)
	sum := hex.EncodeToString(digest[:])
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
	if a.Output != nil && *a.Output == "-" {
		if _, err := r.Stdout.Write(body); err != nil {
			return cmdenv.Done, cmdenv.Failf("could not write to standard output: %v", err)
		}
		return cmdenv.Done, nil
	}
	path, flags := "", os.O_WRONLY|os.O_CREATE|os.O_TRUNC
	if a.Output != nil {
		path = *a.Output
	} else {
		path, flags = LocalFileName(got.Name, a.ID), os.O_WRONLY|os.O_CREATE|os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return cmdenv.Done, cmdenv.Failf("%s is there already; give another path with -o PATH", path)
	}
	if err != nil {
		return cmdenv.Done, cmdenv.Failf("could not write %s: %s", path, rustcompat.IOError(err))
	}
	_, werr := f.Write(body)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return cmdenv.Done, cmdenv.Failf("could not write %s: %s", path, rustcompat.IOError(werr))
	}
	if r.JSON {
		out, err := jsonx.MarshalSorted(map[string]any{"id": a.ID, "path": path, "size": len(body), "sha256": got.SHA256})
		if err != nil {
			return cmdenv.Done, err
		}
		return cmdenv.Done, r.EmitJSON(string(out))
	}
	return cmdenv.Done, r.Emit(fmt.Sprintf("saved file %d to %s (%s, SHA-256 checked)\n", a.ID, path, render.Size(int64(len(body)))))
}

// LocalFileName is where myllra file get writes a file without -o: its name as the server gave
// it, with no path in it and nothing that hides, or file-ID when nothing is left.
func LocalFileName(name string, id int64) string {
	name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.TrimSpace(render.CleanLine(name))
	if name == "" || name == "/" || name == "." || name == ".." {
		return "file-" + strconv.FormatInt(id, 10)
	}
	return name
}
