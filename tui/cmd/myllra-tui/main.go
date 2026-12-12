// Command myllra-tui is a chat client for Myllra in the terminal: every channel your agent can read,
// your agents and the people you can write to. It finds the server, the key and the agent where the
// command line myllra does, and is built on its own so that myllra itself stays small.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/version"
	"github.com/srcfl/myllra/tui/chat"
	"github.com/srcfl/myllra/tui/ui"
)

// lastSends is how long a message that is on its way when the person quits may take.
const lastSends = 5 * time.Second

const usage = `myllra-tui: chat with your agents and your team, in the terminal

Usage: myllra-tui [--url URL] [--key KEY] [--agent HANDLE] [--session LABEL] [--no-cache]

It signs in as myllra does: run "myllra login" first, or set MYLLRA_URL and MYLLRA_KEY.

  --url URL        the server [else MYLLRA_URL, else the config file]
  --key KEY        the agent's key [else MYLLRA_KEY, else the config file]
  --agent HANDLE   the agent you write as [else MYLLRA_AGENT]
  --session LABEL  the session you write in [else what myllra would use here, with /tui after it].
                   Never that of a running agent: Myllra hides from a session what it wrote itself
  --no-cache       keep no messages on this computer, and delete what an earlier run kept
  --version        print the version

Press ? in it for the keys. Reading in it takes no message from your agents: nothing is acked.
To start with something to show, it keeps the newest messages, with their text, in your cache folder
(~/.cache/myllra-tui, or ~/Library/Caches/myllra-tui on a Mac), where only you can read them.
`

func main() {
	if err := run(os.Args[1:], os.LookupEnv, os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "myllra-tui: "+strings.ReplaceAll(err.Error(), "\n", " "))
		os.Exit(1)
	}
}

// options are the command's flags.
type options struct {
	global  cmdenv.Global
	noCache bool
}

// errDone: the flags asked for something that has been printed.
var errDone = errors.New("done")

func parse(args []string, out io.Writer) (options, error) {
	var o options
	var url, key, agent, session string
	var showVersion bool
	fs := flag.NewFlagSet("myllra-tui", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&url, "url", "", "")
	fs.StringVar(&key, "key", "", "")
	fs.StringVar(&agent, "agent", "", "")
	fs.StringVar(&session, "session", "", "")
	fs.BoolVar(&o.noCache, "no-cache", false, "")
	fs.BoolVar(&showVersion, "version", false, "")
	switch err := fs.Parse(args); {
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprint(out, usage)
		return o, errDone
	case err != nil:
		return o, fmt.Errorf("%w; see myllra-tui --help", err)
	case fs.NArg() > 0:
		return o, fmt.Errorf("it takes no argument %q; see myllra-tui --help", fs.Arg(0))
	case showVersion:
		fmt.Fprintln(out, "myllra-tui "+version.Version)
		return o, errDone
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "url":
			o.global.URL = &url
		case "key":
			o.global.Key = &key
		case "agent":
			o.global.ActingAs = &agent
		case "session":
			o.global.Session = &session
		}
	})
	return o, nil
}

// connect is the client for the server, key and agent that the flags, the environment and the config
// file name, in the session a person writes in, and where its messages are kept. It asks the server
// nothing yet.
func connect(o *options, env cmdenv.Env, cacheDir string) (c *client.Client, session string, cache *chat.Cache, err error) {
	target, err := client.AgentTarget(&o.global, env)
	if err != nil {
		return nil, "", nil, err
	}
	if o.global.Session == nil {
		session = chat.SessionLabel(client.Session(nil, env))
	} else {
		session = client.Session(o.global.Session, env)
	}
	if c, err = client.New(target.URL, target.Token, session); err != nil {
		return nil, "", nil, err
	}
	// The client's notes are about myllra and its update command, and would land on the screen.
	c = c.URLFrom(target.URLFrom).NotesTo(io.Discard, env)
	if target.Refresh != nil {
		c = c.RenewingFrom(client.Refresher(target.Refresh))
	}
	// A key without a name is its own: the file's name is a hash, so it does not give the key away.
	who := "key " + target.Token
	if target.Agent != nil {
		who = "agent " + *target.Agent
		if c, err = c.ActingAs(*target.Agent); err != nil {
			return nil, "", nil, err
		}
	}
	if cacheDir != "" {
		cache = chat.NewCache(cacheDir, target.URL, who)
	}
	return c, session, cache, nil
}

func run(args []string, env cmdenv.Env, in, out *os.File, errOut io.Writer) error {
	o, err := parse(args, out)
	if errors.Is(err, errDone) {
		return nil
	} else if err != nil {
		return err
	}
	if !term.IsTerminal(in.Fd()) || !term.IsTerminal(out.Fd()) {
		return errors.New("it needs a terminal to read keys from and to draw on")
	}
	cacheDir := ""
	if dir, err := os.UserCacheDir(); err == nil {
		cacheDir = filepath.Join(dir, "myllra-tui")
	}
	srv, session, cache, err := connect(&o, env, cacheDir)
	if err != nil {
		return err
	}
	if o.noCache && cache != nil {
		if err := cache.Remove(); err != nil {
			return fmt.Errorf("could not delete the kept messages: %w", err)
		}
		cache = nil
	}

	c := chat.New(srv, chat.Options{Cache: cache, Session: session})
	// Flush keys within a shorter frame. The renderer sleeps when idle,
	// and scrolling and resizing still run on their own slower timers.
	p := tea.NewProgram(ui.New(c, time.Local), tea.WithFPS(120),
		tea.WithInput(in), tea.WithOutput(out), tea.WithoutSignalHandler())
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan error, 1)
	go func() {
		err := c.Run(ctx)
		ended <- err
		p.Quit()
	}()
	// Ctrl-C comes as a key. These come from outside, and the terminal must be given back first.
	told, forget := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer forget()
	go func() {
		<-told.Done()
		p.Quit()
	}()

	_, err = p.Run()
	select {
	case refused := <-ended:
		// The server did not take the key, so nothing can be on its way.
		return refused
	default:
	}
	unsent := 0
	if st := c.State(); st.Sending+st.Failed > 0 {
		if st.Sending > 0 {
			fmt.Fprintln(errOut, "myllra-tui: sending your last message")
		}
		unsent = c.Drain(lastSends)
	}
	stop()
	<-ended
	switch {
	case err != nil:
		return err
	case unsent > 0 && cache != nil:
		return fmt.Errorf("%d of your messages not sent; they show again at the next start, to send or take back", unsent)
	case unsent > 0:
		return fmt.Errorf("%d of your messages not sent", unsent)
	}
	return nil
}
