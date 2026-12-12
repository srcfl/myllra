package chat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/client"
)

const (
	// cacheVersion goes up when the file's form changes; a file of another version is not read.
	cacheVersion = 1
	// The cache keeps at most this many messages of each channel, this many in all, and this many
	// bytes.
	cachePerChannel = pageSize
	cacheMessages   = 1000
	cacheBytes      = 2 << 20
)

// Cache is a file with what one agent on one server last saw: who it is, the people and channels it
// can see, the newest messages of each channel with their text, and what it wrote that was not sent.
// It holds no key. Only its owner can read it (0600, in a folder 0700).
type Cache struct{ path string }

// NewCache is the cache in dir for the agent whose messages it keeps, named by what tells it from
// every other: the server's address and the agent's handle, or the key when no handle is known. The
// file's name is a hash, so it gives neither away.
func NewCache(dir, server, agent string) *Cache {
	sum := sha256.Sum256([]byte(server + "\x00" + agent))
	return &Cache{path: filepath.Join(dir, hex.EncodeToString(sum[:16])+".json")}
}

// Remove deletes the file, if there is one.
func (c *Cache) Remove() error {
	if err := os.Remove(c.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// kept is what the file holds.
type kept struct {
	Version  int               `json:"version"`
	Me       *api.Me           `json:"me"`
	Persons  []api.PersonInfo  `json:"persons"`
	Channels []api.ChannelInfo `json:"channels"`
	Spans    map[string]span   `json:"spans"`
	Messages []*api.Message    `json:"messages"`
	Unseen   []int64           `json:"unseen"`
	Top      int64             `json:"top"`
	Unsent   []Pending         `json:"unsent"`
}

// load reads the file. One that is missing, damaged, of another version or too large is as none.
func (c *Cache) load() *kept {
	f, err := os.Open(c.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var k kept
	if json.NewDecoder(io.LimitReader(f, 2*cacheBytes)).Decode(&k) != nil || k.Version != cacheVersion || k.Me == nil {
		return nil
	}
	return &k
}

func (c *Cache) write(k *kept) error {
	for {
		b, err := json.Marshal(k)
		if err != nil {
			return err
		}
		if len(b) <= cacheBytes || len(k.Messages) == 0 {
			// The folder may be there from before with wider rights.
			if os.MkdirAll(filepath.Dir(c.path), 0o700) == nil {
				_ = os.Chmod(filepath.Dir(c.path), 0o700)
			}
			return client.WritePrivateBytes(c.path, b)
		}
		k.dropOldest(len(k.Messages)/4 + 1)
	}
}

// dropOldest leaves out the n oldest messages; the spans then start after them.
func (k *kept) dropOldest(n int) {
	for _, m := range k.Messages[:n] {
		sp := k.Spans[m.Channel]
		sp.Oldest, sp.Whole = m.ID+1, false
		k.Spans[m.Channel] = sp
	}
	k.Messages = k.Messages[n:]
}

// keep is what of the client's state goes into the file. The lock is held.
func (c *Client) keep() *kept {
	s := &c.store
	k := &kept{Version: cacheVersion, Me: s.me, Persons: s.persons, Channels: s.channels, Spans: map[string]span{}, Top: s.top}
	have, skipped := map[string]int{}, map[string]int64{}
	from := len(s.messages)
	for ; from > 0 && len(s.messages)-from < cacheMessages; from-- {
		have[s.messages[from-1].Channel]++
	}
	for name, sp := range s.spans {
		if sp.loaded {
			k.Spans[name] = *sp
		}
	}
	for i, m := range s.messages {
		if have[m.Channel] > cachePerChannel || i < from {
			if i >= from {
				have[m.Channel]--
			}
			skipped[m.Channel] = m.ID
			continue
		}
		k.Messages = append(k.Messages, m)
	}
	for name, id := range skipped {
		sp := k.Spans[name]
		sp.Oldest, sp.Whole = id+1, false
		k.Spans[name] = sp
	}
	for id := range s.unseen {
		k.Unseen = append(k.Unseen, id)
	}
	for _, p := range c.outbox {
		if p.confirmed == 0 {
			k.Unsent = append(k.Unsent, *p)
		}
	}
	return k
}

// restore starts the client from what the file held.
func (c *Client) restore(k *kept) {
	if k == nil {
		return
	}
	s := &c.store
	s.me, s.persons, s.channels = k.Me, k.Persons, k.Channels
	for _, ch := range k.Channels {
		sp := k.Spans[ch.Name]
		sp.loaded = sp.Newest > 0 || sp.Whole
		s.spans[ch.Name] = &sp
	}
	// What is in the file was there before this run; what comes on top is new to the person.
	s.startID = k.Top
	list := make([]api.Message, 0, len(k.Messages))
	for _, m := range k.Messages {
		if m != nil {
			list = append(list, *m)
		}
	}
	s.add(list)
	s.top = max(s.top, k.Top)
	for _, id := range k.Unseen {
		if s.byID[id] != nil {
			s.unseen[id] = true
		}
	}
	for _, p := range k.Unsent {
		if p.Problem == "" {
			p.Problem = "the client was closed before the server answered"
		}
		c.outbox = append(c.outbox, &p)
	}
}

// save writes what changed to the cache, a little after it did and once more at the end.
func (c *Client) save(ctx context.Context) {
	if c.cache == nil {
		return
	}
	for rest(ctx, c.timing.Save, nil) {
		c.saveNow()
	}
	c.saveNow()
}

func (c *Client) saveNow() {
	c.mu.Lock()
	if c.saved || c.store.me == nil {
		c.mu.Unlock()
		return
	}
	k := c.keep()
	c.saved = true
	c.mu.Unlock()
	// A cache that cannot be written only makes the next start slower.
	_ = c.cache.write(k)
}
