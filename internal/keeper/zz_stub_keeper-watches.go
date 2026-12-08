package keeper

import (
	"context"
	"time"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

// Watch is one thing the keeper looks at.
type Watch string

const (
	WatchCI      Watch = "ci"
	WatchHealth  Watch = "health"
	WatchAsks    Watch = "asks"
	WatchRouting Watch = "routing"
	WatchGate    Watch = "gate"
	WatchDigest  Watch = "digest"
)

// WatchEvery is a watch and how often it runs.
type WatchEvery struct {
	Watch Watch
	Every time.Duration
}

// Watches are the watches cfg switches on.
func Watches(cfg *Config) []WatchEvery { panic("not ported: keeper-watches") }

// Keeper runs the watches.
type Keeper struct{}

// NewKeeper makes the keeper for cfg.
func NewKeeper(r *cmdenv.Run, cfg Config) (*Keeper, error) { panic("not ported: keeper-watches") }

func (k *Keeper) Start(ctx context.Context) error       { panic("not ported: keeper-watches") }
func (k *Keeper) Save()                                 { panic("not ported: keeper-watches") }
func (k *Keeper) RunWatch(ctx context.Context, w Watch) { panic("not ported: keeper-watches") }
func (k *Keeper) Once(ctx context.Context)              { panic("not ported: keeper-watches") }
func (k *Keeper) Forever(ctx context.Context)           { panic("not ported: keeper-watches") }

// Describe is myllra keeper status as text.
func Describe(cfg *Config, s *State) string { panic("not ported: keeper-watches") }
