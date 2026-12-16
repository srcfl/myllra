package client

import (
	"context"
	"errors"
	"os"
	"strings"
	"syscall"

	"github.com/srcfl/myllra/internal/render"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// TokenSource renews a token that stopped working (refactor: the Rust Client read and wrote the
// config file itself; now it only asks its source). Renew returns the new token, or "" with nil
// when it cannot renew.
type TokenSource interface {
	// Expiry is when the current token stops working, seconds since 1970; 0 when unknown.
	Expiry() int64
	// Renew is called with the token that was refused (or is about to run out), once at a time
	// per client.
	Renew(ctx context.Context, used string) (token string, expiresAt int64, err error)
}

// Refresher is the TokenSource of a login that can renew its token (Client::renewing_from with
// oauth::refresh_stored). *RefreshSource is one already; this names it for callers that want
// the interface. A nil src gives a nil TokenSource.
func Refresher(src *RefreshSource) TokenSource {
	if src == nil {
		return nil
	}
	return src
}

// Expiry is when the token the file held at the start stops working; 0 when the file did not
// say.
func (s *RefreshSource) Expiry() int64 {
	if s.ExpiresAt == nil {
		return 0
	}
	return *s.ExpiresAt
}

// Renew renews the key that used was read from, in the config file s names, and returns the
// key to send now. Its failures are *cmdenv.Fail, worded for the user.
//
// It holds a lock on <config>.lock from reading the file to writing it. The server rotates
// refresh tokens and takes a second use of one as theft, revoking the whole sign-in; the lock
// keeps two commands that run at once (a wait in the background and a post) from both spending
// the same one. Whoever comes second finds a new key in the file and uses that. myllra login
// takes it too while it writes, so neither writes back an entry the other has replaced. The
// Rust build takes the same lock (flock), so the two builds can share a file.
func (s *RefreshSource) Renew(ctx context.Context, used string) (string, int64, error) {
	unlock, err := LockConfig(ctx, s.ConfigPath)
	if err != nil {
		return "", 0, err
	}
	defer unlock()

	file, err := ReadFile(s.ConfigPath)
	if err != nil {
		return "", 0, err
	}
	signInAgain := func() string {
		return "sign in again: myllra login --agent " + render.CleanLine(s.Agent) + " --oauth"
	}
	entry, ok := file.Agents[s.Agent]
	if !ok {
		return "", 0, failf("%s no longer holds a key for %s; %s", s.ConfigPath, render.CleanLine(s.Agent), signInAgain())
	}
	if !sameConfigServer(s.server, file.URL) {
		return "", 0, failf("the server in %s changed; check the address and restart the command", s.ConfigPath)
	}
	if entry.Key != "" && entry.Key != used {
		// Another command renewed it while this one waited for the lock.
		return entry.Key, deref(entry.ExpiresAt), nil
	}
	if !entry.CanRefresh() {
		return "", 0, failf("the sign-in has run out; %s", signInAgain())
	}
	tokens, fail := refreshGrant(ctx, *entry.TokenEndpoint, *entry.ClientID, *entry.RefreshToken)
	if fail != nil {
		if fail.refused {
			return "", 0, failf("the sign-in has expired or been revoked (%s); %s", fail.message, signInAgain())
		}
		// The refresh token is still in the file and may well work next time.
		return "", 0, failf("could not renew the sign-in (%s); try again in a moment", fail.message)
	}
	renewed := tokens.AgentKey()
	file.Agents[s.Agent] = renewed
	if err := WriteFile(s.ConfigPath, &file); err != nil {
		return "", 0, failf("renewed the sign-in but could not write %s: %s", s.ConfigPath, err)
	}
	return renewed.Key, deref(renewed.ExpiresAt), nil
}

// A file without a URL can be used with --url. Adding or removing its
// address still means the login may now belong to another server.
func sameConfigServer(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return SameServer(*a, *b)
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// LockConfig takes the lock on <config>.lock beside the config file at configPath, waiting for
// it as long as ctx lets; unlock lets it go. Whatever rewrites the config file holds it from
// reading the file to writing it: a renewal (Renew), myllra login and myllra agent rename. Its
// failure is ctx's error, or a *cmdenv.Fail worded for the user.
func LockConfig(ctx context.Context, configPath string) (unlock func(), err error) {
	unlock, err = lockFile(ctx, lockPathFor(configPath))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, failf("could not lock the config file: %s", rustcompat.IOError(err))
	}
	return unlock, nil
}

// lockPathFor is config.toml.lock beside config.toml.
func lockPathFor(configPath string) string {
	dir, name, _ := splitLast(configPath)
	if name == "" {
		name = "config.toml"
	}
	name += ".lock"
	if !strings.Contains(strings.TrimRight(configPath, "/"), "/") {
		return name
	}
	if dir == "" {
		return "/" + name
	}
	return rustcompat.JoinPath(dir, name)
}

// ErrLocked is TryLockConfig's answer when another process holds the lock.
var ErrLocked = errors.New("another process holds the lock")

// TryLockConfig takes the same lock as LockConfig, beside any config file, but does not wait: it
// fails with ErrLocked when another process holds it. The system lets the lock go when its process
// ends, however it ends, and the programs that process started do not hold it.
func TryLockConfig(configPath string) (unlock func(), err error) {
	f, err := openLock(lockPathFor(configPath))
	if err != nil {
		return nil, err
	}
	if err := flock(f, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// openLock opens the lock file at path, made with mode 0600 if it is not there. A folder it has to
// make gets mode 0700, as WriteFile gives it: the lock sits beside the config file, and the first
// login takes the lock before it writes the file.
func openLock(path string) (*os.File, error) {
	if dir, _, _ := splitLast(path); strings.Contains(path, "/") && dir != "" {
		if err := rustcompat.CreateDirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
}

// lockFile takes an exclusive flock on path, waiting for it as long as ctx lets. unlock lets it go.
func lockFile(ctx context.Context, path string) (unlock func(), err error) {
	f, err := openLock(path)
	if err != nil {
		return nil, err
	}
	locked := make(chan error, 1)
	go func() { locked <- flock(f, syscall.LOCK_EX) }()
	release := func() {
		_ = flock(f, syscall.LOCK_UN)
		_ = f.Close()
	}
	select {
	case err := <-locked:
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		return release, nil
	case <-ctx.Done():
		// The lock may still come; let it go as soon as it does.
		go func() {
			if <-locked == nil {
				release()
				return
			}
			_ = f.Close()
		}()
		return nil, ctx.Err()
	}
}

func flock(f *os.File, how int) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := raw.Control(func(fd uintptr) {
		for {
			ferr = syscall.Flock(int(fd), how)
			if ferr != syscall.EINTR {
				return
			}
		}
	}); err != nil {
		return err
	}
	return ferr
}
