// Package gateway is the small server in front of the web app. It serves the app's files, keeps a
// person's sign-in in a sealed cookie that the app's JavaScript cannot read, and passes on to Myllra
// the few requests the app makes. It stores nothing: what it must remember lives in that cookie and,
// for push, in Myllra's own webhooks (package push).
package gateway

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/srcfl/myllra/pwa/push"
)

// Config is what the gateway runs with. FromEnv reads it; README.md says what each setting does.
type Config struct {
	// Upstream is the Myllra the app talks to, and Public the app's own address; neither ends in a
	// slash.
	Upstream string
	Public   string
	// Secret seals the cookies and push grants. Previous still opens what it sealed before a change.
	Secret, Previous string
	// KeyLogin lets a person sign in with an agent key.
	KeyLogin bool
	// Push sends notifications; nil leaves them out.
	Push *push.Sender
	// App is the built app; nil when it was not built.
	App fs.FS
	Log *slog.Logger
	// Listen is the address the server takes requests on.
	Listen string
}

// minSecret is the shortest secret taken.
const minSecret = 32

// FromEnv reads the settings. Its errors name a setting, and never show the value of a secret one.
func FromEnv(env func(string) string) (Config, error) {
	c := Config{
		Secret:   env("MYLLRA_WEB_SECRET"),
		Previous: env("MYLLRA_WEB_SECRET_PREVIOUS"),
		KeyLogin: env("MYLLRA_WEB_KEY_LOGIN") == "1",
	}
	var err error
	if c.Upstream, err = origin(env("MYLLRA_WEB_UPSTREAM")); err != nil {
		return c, fmt.Errorf("MYLLRA_WEB_UPSTREAM is the address of the Myllra server, such as https://myllra.example.com: %w", err)
	}
	if c.Public, err = origin(env("MYLLRA_WEB_PUBLIC_URL")); err != nil {
		return c, fmt.Errorf("MYLLRA_WEB_PUBLIC_URL is the address people open the app at, such as https://app.example.com: %w", err)
	}
	if u, _ := url.Parse(c.Public); u.Scheme != "https" && !loopback(u.Hostname()) {
		return c, errors.New("MYLLRA_WEB_PUBLIC_URL must be https: browsers install no app, and send no notifications, without it")
	}
	if len(c.Secret) < minSecret {
		return c, fmt.Errorf("MYLLRA_WEB_SECRET must be at least %d characters; openssl rand -hex 32 makes one", minSecret)
	}
	if c.Previous != "" && len(c.Previous) < minSecret {
		return c, fmt.Errorf("MYLLRA_WEB_SECRET_PREVIOUS must be at least %d characters", minSecret)
	}
	if private := env("MYLLRA_WEB_VAPID_PRIVATE_KEY"); private != "" {
		vapid, err := push.NewVapid(private, env("MYLLRA_WEB_VAPID_SUBJECT"))
		if err != nil {
			return c, fmt.Errorf("MYLLRA_WEB_VAPID_PRIVATE_KEY and MYLLRA_WEB_VAPID_SUBJECT: %w", err)
		}
		c.Push = push.NewSender(vapid, false)
	}
	port := env("PORT")
	if port == "" {
		port = "8788"
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return c, errors.New("PORT is not a port number")
	}
	c.Listen = net.JoinHostPort(env("MYLLRA_WEB_BIND"), port)
	return c, nil
}

// origin is s as scheme://host[:port], which is all an address here may hold.
func origin(s string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return "", errors.New("it must be an http or https address")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return "", errors.New("it must have no path, user or query")
	}
	// As a browser writes an Origin: in lower case, and without the port that goes without saying.
	host := strings.ToLower(u.Host)
	if port := map[string]string{"https": ":443", "http": ":80"}[u.Scheme]; strings.HasSuffix(host, port) {
		host = strings.TrimSuffix(host, port)
	}
	return u.Scheme + "://" + host, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}
