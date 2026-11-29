package twitch

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ygelfand/libcountertop/pkg/runtime/safe"
)

const (
	chatURL     = "wss://irc-ws.chat.twitch.tv:443"
	chatKeep    = 60
	chatLongest = 160
	chatRetry   = 30 * time.Second
	fallbackHue = "#bf94ff"
)

// Message is one chat line.
type Message struct {
	Name   string
	Color  string
	Text   string
	Action bool
	At     time.Time
}

// Chat reads one channel's chat anonymously, keeping the newest lines.
type Chat struct {
	Changed func()

	mu     sync.Mutex
	lines  []Message
	cancel context.CancelFunc
	login  string
}

// Join follows a channel's chat; an empty login leaves.
func (c *Chat) Join(login string) {
	login = strings.ToLower(login)
	c.mu.Lock()
	if login == c.login {
		c.mu.Unlock()
		return
	}
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	c.login, c.lines = login, nil
	if login == "" {
		c.mu.Unlock()
		c.changed()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.mu.Unlock()
	c.changed()
	slog.Debug("twitch chat join", "channel", login)
	safe.Go("twitch chat", func() { c.run(ctx, login) })
}

// Lines are the newest messages, oldest first.
func (c *Chat) Lines() []Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Message(nil), c.lines...)
}

func (c *Chat) changed() {
	if c.Changed != nil {
		c.Changed()
	}
}

func (c *Chat) run(ctx context.Context, login string) {
	retry := 0
	for ctx.Err() == nil {
		began := time.Now()
		err := c.read(ctx, login)
		if ctx.Err() != nil {
			return
		}
		if time.Since(began) > time.Minute {
			retry = 0
		}
		wait := min(chatRetry, time.Second<<retry)
		if err != nil {
			slog.Info("twitch chat lost", "channel", login, "err", err)
		}
		retry = min(retry+1, 5)
		slog.Debug("twitch chat closed", "channel", login, "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (c *Chat) read(ctx context.Context, login string) error {
	d := websocket.Dialer{HandshakeTimeout: callTime}
	dialing, cancel := context.WithTimeout(ctx, callTime)
	conn, _, err := d.DialContext(dialing, chatURL, nil)
	cancel()
	if err != nil {
		slog.Warn("twitch chat", "channel", login, "err", err)
		return err
	}
	slog.Info("twitch chat joined", "channel", login)
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	nick := "justinfan" + strconv.Itoa(10000+rand.IntN(80000))
	for _, line := range []string{
		"CAP REQ :twitch.tv/tags", "PASS SCHMOOPIIE", "NICK " + nick, "JOIN #" + login,
	} {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(line+"\r\n")); err != nil {
			return err
		}
	}
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(string(data), "\r\n") {
			switch {
			case strings.HasPrefix(line, "PING"):
				_ = conn.WriteMessage(websocket.TextMessage, []byte("PONG :tmi.twitch.tv\r\n"))
			case strings.Contains(line, " PRIVMSG "):
				if m, ok := privmsg(line); ok {
					c.add(m)
				}
			}
		}
	}
}

func (c *Chat) add(m Message) {
	c.mu.Lock()
	c.lines = append(c.lines, m)
	if over := len(c.lines) - chatKeep; over > 0 {
		c.lines = append([]Message(nil), c.lines[over:]...)
	}
	c.mu.Unlock()
	c.changed()
}

var hexColor = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

func privmsg(line string) (Message, bool) {
	tags := map[string]string{}
	rest := line
	if strings.HasPrefix(line, "@") {
		raw, after, ok := strings.Cut(line[1:], " ")
		if !ok {
			return Message{}, false
		}
		rest = after
		for kv := range strings.SplitSeq(raw, ";") {
			k, v, _ := strings.Cut(kv, "=")
			tags[k] = v
		}
	}
	_, body, ok := strings.Cut(rest, " PRIVMSG ")
	if !ok {
		return Message{}, false
	}
	_, text, ok := strings.Cut(body, " :")
	if !ok {
		return Message{}, false
	}
	m := Message{Name: strings.ReplaceAll(tags["display-name"], `\s`, " "), At: time.Now()}
	if m.Name == "" && strings.HasPrefix(rest, ":") {
		m.Name, _, _ = strings.Cut(rest[1:], "!")
	}
	if strings.HasPrefix(text, "\x01ACTION ") {
		m.Action = true
		text = strings.TrimSuffix(strings.TrimPrefix(text, "\x01ACTION "), "\x01")
	}
	if r := []rune(text); len(r) > chatLongest {
		text = string(r[:chatLongest]) + "…"
	}
	m.Text = text
	m.Color = readable(tags["color"])
	return m, m.Name != ""
}

// readable keeps a name colour bright enough to read on the dark chat background.
func readable(c string) string {
	if !hexColor.MatchString(c) {
		return fallbackHue
	}
	v, _ := strconv.ParseUint(c[1:], 16, 32)
	r, g, b := float64(v>>16&0xff), float64(v>>8&0xff), float64(v&0xff)
	if 0.3*r+0.59*g+0.11*b < 70 {
		return fallbackHue
	}
	return c
}
