package db

import (
	"context"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// RetryPause is how long the LISTEN waits before it tries again after it could not connect.
const RetryPause = time.Second

// Listener is the one LISTEN connection per process, outside the request pool. Each
// notification on NotifyChannel wakes every wait and stream this process holds; they then look
// in the database themselves.
type Listener struct {
	// Log hears of a lost connection and of failures to make a new one; nil is slog.Default().
	Log *slog.Logger

	url  string
	conn *pgx.Conn
}

// Listen connects and starts LISTEN on NotifyChannel. Start calls it before it returns, so no
// message posted after the server is up can slip past the waiters.
func Listen(ctx context.Context, url string) (*Listener, error) {
	l := &Listener{url: url}
	if err := l.connect(ctx); err != nil {
		return nil, err
	}
	return l, nil
}

// Run feeds notifications into hub until ctx ends: Bump(payload id) for each, Bump(MaxInt64)
// after a lost connection, and a new connection one second after a failure. It closes the
// connection when it returns.
//
// A notification carries the id of the message that was committed; one that is not a number
// counts as "look again" (MaxInt64). Once a new connection listens, every waiter is woken to
// look again, since whatever was posted while none listened was not heard.
func (l *Listener) Run(ctx context.Context, hub *Hub) {
	defer l.Close()
	for {
		if l.conn == nil {
			if err := l.connect(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				l.log().Warn("LISTEN failed; trying again in 1 s", "error", err.Error())
				hub.Bump(math.MaxInt64)
				pause := time.NewTimer(RetryPause)
				select {
				case <-ctx.Done():
					pause.Stop()
					return
				case <-pause.C:
				}
				continue
			}
			hub.Bump(math.MaxInt64)
		}
		n, err := l.conn.WaitForNotification(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			// Notifications may be lost: the next round connects anew and wakes everyone.
			l.log().Warn("lost the LISTEN connection; connecting again", "error", err.Error())
			l.Close()
			continue
		}
		hub.Bump(NotifiedID(n.Payload))
	}
}

// Close closes the connection. Run does so itself when it ends; call Close only for a Listener
// that never ran.
func (l *Listener) Close() {
	if l.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = l.conn.Close(ctx)
	l.conn = nil
}

func (l *Listener) connect(ctx context.Context) error {
	conn, err := Connect(ctx, l.url)
	if err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `LISTEN "`+NotifyChannel+`"`); err != nil {
		closing, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(closing)
		return err
	}
	l.conn = conn
	return nil
}

func (l *Listener) log() *slog.Logger {
	if l.Log != nil {
		return l.Log
	}
	return slog.Default()
}

// NotifiedID reads the message id a notification carries, or math.MaxInt64 when it carries
// none, so that every waiter looks again.
func NotifiedID(payload string) int64 {
	id, err := strconv.ParseInt(strings.TrimSpace(payload), 10, 64)
	if err != nil {
		return math.MaxInt64
	}
	return id
}
